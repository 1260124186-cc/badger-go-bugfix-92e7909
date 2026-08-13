package sqlite

import (
	"encoding/binary"
	"fmt"
)

type payloadDecode struct {
	LocalPayload      []byte
	PayloadOffset     int
	LocalPayloadBytes uint64
	OverflowFirstPage *uint32
	OverflowOffset    int
}

func cellLocalPayload(cell []byte, pageKind PageKindType, payloadSize uint64, usablePageBytes uint16) ([]byte, *uint32, error) {
	result, err := decodeCellLocalPayload(cell, pageKind, payloadSize, usablePageBytes)
	if err != nil {
		return nil, nil, err
	}
	return result.LocalPayload, result.OverflowFirstPage, nil
}

func decodeCellLocalPayload(cell []byte, pageKind PageKindType, payloadSize uint64, usablePageBytes uint16) (*payloadDecode, error) {
	localBytes, err := localPayloadBytes(pageKind, payloadSize, usablePageBytes)
	if err != nil {
		return nil, err
	}

	payloadOffset, err := payloadStartOffset(cell, pageKind)
	if err != nil {
		return nil, err
	}
	if payloadOffset > len(cell) {
		return nil, fmt.Errorf("payload start offset %d exceeds cell bytes %d", payloadOffset, len(cell))
	}
	if uint64(payloadOffset)+localBytes > uint64(len(cell)) {
		return nil, fmt.Errorf("cell payload is truncated: need %d local payload bytes, have %d", localBytes, uint64(len(cell))-uint64(payloadOffset))
	}

	start := payloadOffset
	end := payloadOffset + int(localBytes)
	payload := make([]byte, int(localBytes))
	copy(payload, cell[start:end])

	if localBytes < payloadSize {
		if end+4 > len(cell) {
			return nil, fmt.Errorf("overflow pointer is truncated: need 4 bytes, have %d", len(cell)-end)
		}
		firstOverflow := binary.BigEndian.Uint32(cell[end : end+4])
		return &payloadDecode{
			LocalPayload:      payload,
			PayloadOffset:     payloadOffset,
			LocalPayloadBytes: localBytes,
			OverflowFirstPage: &firstOverflow,
			OverflowOffset:    end,
		}, nil
	}

	return &payloadDecode{
		LocalPayload:      payload,
		PayloadOffset:     payloadOffset,
		LocalPayloadBytes: localBytes,
	}, nil
}

// readOverflowChain 跟随 SQLite 溢出页链读取剩余 payload。
// 每个溢出页前 4 字节是下一个溢出页号（0 表示链终止），其余为 payload 字节。
// remaining 为还需读取的字节数（总 payload 大小减去本地已存字节）。
// 用 visited 集合防止溢出链成环导致死循环，坏页返回错误交由调用方降级。
func (i *Inspector) readOverflowChain(firstPage uint32, remaining uint64) ([]byte, error) {
	if i == nil {
		return nil, fmt.Errorf("inspector is not open")
	}
	if remaining == 0 {
		return nil, nil
	}

	usable := i.dbHeader.PageSize - uint32(i.dbHeader.ReservedBytesPerPage)
	if usable <= 4 {
		return nil, fmt.Errorf("usable page size %d too small for overflow page", usable)
	}

	out := make([]byte, 0, remaining)
	visited := map[uint32]bool{}
	current := firstPage
	for remaining > 0 {
		if current == 0 {
			return nil, fmt.Errorf("overflow chain ended before payload was complete: %d bytes still missing", remaining)
		}
		if visited[current] {
			return nil, fmt.Errorf("overflow chain contains cycle at page %d", current)
		}
		visited[current] = true

		page, err := i.readPage(current)
		if err != nil {
			return nil, fmt.Errorf("read overflow page %d: %w", current, err)
		}
		if len(page) < 4 {
			return nil, fmt.Errorf("overflow page %d is truncated", current)
		}

		next := binary.BigEndian.Uint32(page[0:4])
		chunk := page[4:usable]
		take := uint64(len(chunk))
		if take > remaining {
			take = remaining
		}
		out = append(out, chunk[:take]...)
		remaining -= take
		current = next
	}

	return out, nil
}

// assembleTableLeafPayload 把 table leaf cell 的本地 payload 与溢出链拼接成完整 payload。
// 无溢出时直接返回本地 payload；有溢出时本地 payload + 溢出链剩余字节。
// cell.Meta.StartOffset 是该 cell 在页内的起始偏移，page.BTreePage.Raw 是整页原始字节。
func (i *Inspector) assembleTableLeafPayload(cell TableLeafCell, page *PageInspection) ([]byte, error) {
	if i == nil || i.dbHeader == nil {
		return nil, fmt.Errorf("database header is not loaded")
	}
	if page == nil {
		return nil, fmt.Errorf("page inspection is nil")
	}

	start := cell.Meta.StartOffset
	if start < 0 || start >= len(page.BTreePage.Raw) {
		return nil, fmt.Errorf("cell offset %d out of page bounds %d", start, len(page.BTreePage.Raw))
	}
	cellBytes := page.BTreePage.Raw[start:]

	payloadInfo, err := decodeCellLocalPayload(cellBytes, LeafTableBTreePage, cell.PayloadSize.Value, page.BTreePage.UsablePageBytes)
	if err != nil {
		return nil, fmt.Errorf("payload extraction: %w", err)
	}

	if payloadInfo.OverflowFirstPage == nil {
		return payloadInfo.LocalPayload, nil
	}

	remaining := cell.PayloadSize.Value - uint64(len(payloadInfo.LocalPayload))
	overflow, err := i.readOverflowChain(*payloadInfo.OverflowFirstPage, remaining)
	if err != nil {
		return nil, fmt.Errorf("overflow chain: %w", err)
	}

	full := make([]byte, 0, uint64(len(payloadInfo.LocalPayload))+remaining)
	full = append(full, payloadInfo.LocalPayload...)
	full = append(full, overflow...)
	return full, nil
}

func localPayloadBytes(pageKind PageKindType, payloadSize uint64, usablePageBytes uint16) (uint64, error) {
	usable := int64(usablePageBytes)
	if usable < 12 {
		return 0, fmt.Errorf("usable page bytes %d are invalid for payload distribution", usablePageBytes)
	}

	m := ((usable - 12) * 32 / 255) - 23
	if m < 0 {
		return 0, fmt.Errorf("computed minimum local payload %d is invalid", m)
	}

	var x int64
	switch pageKind {
	case LeafTableBTreePage:
		x = usable - 35
	case LeafIndexBTreePage, InteriorIndexBTreePage:
		x = ((usable - 12) * 64 / 255) - 23
	default:
		return 0, fmt.Errorf("page kind 0x%02x does not carry record payload", pageKind)
	}

	if x < 0 {
		return 0, fmt.Errorf("computed maximum local payload %d is invalid", x)
	}

	if payloadSize <= uint64(x) {
		return payloadSize, nil
	}

	k := m + (int64((payloadSize - uint64(m)) % uint64(usable-4)))
	if k <= x {
		return uint64(k), nil
	}
	return uint64(m), nil
}

func payloadStartOffset(cell []byte, pageKind PageKindType) (int, error) {
	switch pageKind {
	case LeafTableBTreePage:
		_, payloadVarintBytes, err := decodeVarint(cell)
		if err != nil {
			return 0, fmt.Errorf("table leaf payload size varint: %w", err)
		}
		_, rowIDVarintBytes, err := decodeVarint(cell[payloadVarintBytes:])
		if err != nil {
			return 0, fmt.Errorf("table leaf rowid varint: %w", err)
		}
		return payloadVarintBytes + rowIDVarintBytes, nil
	case LeafIndexBTreePage:
		_, payloadVarintBytes, err := decodeVarint(cell)
		if err != nil {
			return 0, fmt.Errorf("index leaf payload size varint: %w", err)
		}
		return payloadVarintBytes, nil
	case InteriorIndexBTreePage:
		if len(cell) < 4 {
			return 0, fmt.Errorf("index interior cell is truncated: expected at least 4 bytes, got %d", len(cell))
		}
		_, payloadVarintBytes, err := decodeVarint(cell[4:])
		if err != nil {
			return 0, fmt.Errorf("index interior payload size varint: %w", err)
		}
		return 4 + payloadVarintBytes, nil
	default:
		return 0, fmt.Errorf("page kind 0x%02x does not carry record payload", pageKind)
	}
}
