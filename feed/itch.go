// Package feed implements a NASDAQ ITCH 5.0 binary protocol parser.
//
// ITCH is an outbound market-data feed. Over TCP/SoupBinTCP each message is
// framed with a 2-byte big-endian length prefix followed by that many body
// bytes; the first body byte is the message-type character. All multi-byte
// integers in the protocol are big-endian.
//
// This parser decodes a subset of message types into typed structs and returns
// a generic Unknown{} for any type it does not model (skipping its body so the
// stream stays aligned). It is analytics tooling that feeds the backtester; it
// is NOT on the engine hot path, so it favours clarity over zero-allocation.
package feed

import (
	"bufio"
	"encoding/binary"
	"fmt"
	"io"
)

// Message is implemented by every decoded ITCH message. Type returns the
// single-byte message-type character. Timestamp returns the 6-byte
// nanoseconds-since-midnight value where the message carries one, or 0 when it
// does not (e.g. Unknown).
type Message interface {
	Type() byte
	Timestamp() int64
}

// PriceToCents converts an ITCH raw price (4-byte big-endian, in units of
// 1/10000 of a dollar) into the engine's fixed-point cents (1/100 of a dollar).
//
// raw is in 10000ths of a dollar, cents are 100ths, so the conversion is
// raw / 100. This integer division TRUNCATES any sub-cent remainder: a price of
// 150.2549 (raw 1502549) becomes 150.25 (15025 cents), silently dropping the
// 0.0049. That is acceptable for our fixed-point engine, which has no sub-cent
// representation, but callers needing sub-cent fidelity must handle raw directly.
func PriceToCents(raw uint32) uint64 {
	return uint64(raw) / 100
}

// readUint48 decodes a 6-byte big-endian unsigned integer (ITCH timestamp) from
// b into an int64. ITCH timestamps are nanoseconds since midnight and always fit
// comfortably in the positive range of an int64 (max ~8.64e13 for 24h).
func readUint48(b []byte) int64 {
	return int64(b[0])<<40 | int64(b[1])<<32 | int64(b[2])<<24 |
		int64(b[3])<<16 | int64(b[4])<<8 | int64(b[5])
}

// Parser decodes a framed ITCH 5.0 byte stream one message at a time.
type Parser struct {
	r *bufio.Reader
	// lenBuf is a reusable 2-byte scratch buffer for the length prefix.
	lenBuf [2]byte
}

// NewParser wraps r in a buffered reader and returns a ready-to-use Parser.
func NewParser(r io.Reader) *Parser {
	return &Parser{r: bufio.NewReader(r)}
}

// Next reads the next framed message from the stream and decodes it.
//
// It returns io.EOF exactly when the stream ends cleanly on a message boundary
// (i.e. the length prefix cannot be read because no bytes remain). A truncated
// message mid-frame yields io.ErrUnexpectedEOF. Unknown message types are read,
// skipped, and returned as Unknown so decoding can continue.
func (p *Parser) Next() (Message, error) {
	// Read the 2-byte big-endian length prefix. A clean EOF here means the
	// stream ended on a message boundary; propagate it verbatim.
	if _, err := io.ReadFull(p.r, p.lenBuf[:]); err != nil {
		if err == io.ErrUnexpectedEOF {
			// Partial length prefix: treat as a clean end but surface the
			// short read so callers can detect corruption if they care.
			return nil, io.ErrUnexpectedEOF
		}
		return nil, err // includes io.EOF at a clean boundary
	}
	length := binary.BigEndian.Uint16(p.lenBuf[:])
	if length == 0 {
		return nil, fmt.Errorf("feed: zero-length message frame")
	}

	body := make([]byte, length)
	if _, err := io.ReadFull(p.r, body); err != nil {
		if err == io.EOF {
			// Body promised by the prefix but absent: the frame is truncated.
			return nil, io.ErrUnexpectedEOF
		}
		return nil, err
	}

	return decode(body)
}

// decode dispatches a full message body (type byte first) to the right struct.
// Callers guarantee len(body) >= 1.
func decode(body []byte) (Message, error) {
	msgType := body[0]
	switch msgType {
	case 'S':
		return decodeSystemEvent(body)
	case 'A':
		return decodeAddOrder(body)
	case 'F':
		return decodeAddOrderMPID(body)
	case 'E':
		return decodeOrderExecuted(body)
	case 'C':
		return decodeOrderExecutedWithPrice(body)
	case 'X':
		return decodeOrderCancel(body)
	case 'D':
		return decodeOrderDelete(body)
	case 'U':
		return decodeOrderReplace(body)
	case 'P':
		return decodeTradeNonCross(body)
	default:
		// Unknown type: we already consumed the framed body, so just report it.
		return Unknown{MsgType: msgType}, nil
	}
}

// checkLen returns a descriptive error if body is shorter than want.
func checkLen(body []byte, want int, name string) error {
	if len(body) < want {
		return fmt.Errorf("feed: %s message too short: have %d bytes, need %d", name, len(body), want)
	}
	return nil
}

// ---------------------------------------------------------------------------
// Message types.
//
// Every layout follows the NASDAQ ITCH 5.0 spec. Offsets below are relative to
// the start of the body (the type byte is at offset 0). Common header:
//   type(1) stockLocate(2) trackingNumber(2) timestamp(6) ...  -> payload at 11.
// ---------------------------------------------------------------------------

// Unknown is returned for any message type this parser does not model. The body
// has already been consumed from the stream; only the type byte is retained.
type Unknown struct {
	MsgType byte
}

func (u Unknown) Type() byte       { return u.MsgType }
func (u Unknown) Timestamp() int64 { return 0 }

// SystemEvent ('S'): market-wide event (start/end of messages, trading hours…).
// Layout: type(1) stockLocate(2) trackingNumber(2) timestamp(6) eventCode(1).
type SystemEvent struct {
	StockLocate    uint16
	TrackingNumber uint16
	TimestampNs    int64
	EventCode      byte
}

func (m SystemEvent) Type() byte       { return 'S' }
func (m SystemEvent) Timestamp() int64 { return m.TimestampNs }

func decodeSystemEvent(b []byte) (Message, error) {
	if err := checkLen(b, 12, "SystemEvent"); err != nil {
		return nil, err
	}
	return SystemEvent{
		StockLocate:    binary.BigEndian.Uint16(b[1:3]),
		TrackingNumber: binary.BigEndian.Uint16(b[3:5]),
		TimestampNs:    readUint48(b[5:11]),
		EventCode:      b[11],
	}, nil
}

// AddOrder ('A'): a new visible limit order added to the book.
// Layout: type(1) stockLocate(2) trackingNumber(2) timestamp(6) orderRef(8)
//
//	buySell(1 'B'/'S') shares(4) stock(8 space-padded) price(4).
type AddOrder struct {
	StockLocate    uint16
	TrackingNumber uint16
	TimestampNs    int64
	OrderRef       uint64
	BuySell        byte // 'B' or 'S'
	Shares         uint32
	Stock          string // trimmed of trailing spaces
	PriceRaw       uint32 // 1/10000 dollar; use PriceToCents for engine units
}

func (m AddOrder) Type() byte       { return 'A' }
func (m AddOrder) Timestamp() int64 { return m.TimestampNs }

func decodeAddOrder(b []byte) (Message, error) {
	if err := checkLen(b, 36, "AddOrder"); err != nil {
		return nil, err
	}
	return AddOrder{
		StockLocate:    binary.BigEndian.Uint16(b[1:3]),
		TrackingNumber: binary.BigEndian.Uint16(b[3:5]),
		TimestampNs:    readUint48(b[5:11]),
		OrderRef:       binary.BigEndian.Uint64(b[11:19]),
		BuySell:        b[19],
		Shares:         binary.BigEndian.Uint32(b[20:24]),
		Stock:          trimStock(b[24:32]),
		PriceRaw:       binary.BigEndian.Uint32(b[32:36]),
	}, nil
}

// AddOrderMPID ('F'): like AddOrder but with a trailing 4-char market-participant
// ID (attribution). Layout: AddOrder fields... then attribution(4).
type AddOrderMPID struct {
	StockLocate    uint16
	TrackingNumber uint16
	TimestampNs    int64
	OrderRef       uint64
	BuySell        byte
	Shares         uint32
	Stock          string
	PriceRaw       uint32
	Attribution    string // 4-char MPID, trailing spaces trimmed
}

func (m AddOrderMPID) Type() byte       { return 'F' }
func (m AddOrderMPID) Timestamp() int64 { return m.TimestampNs }

func decodeAddOrderMPID(b []byte) (Message, error) {
	if err := checkLen(b, 40, "AddOrderMPID"); err != nil {
		return nil, err
	}
	return AddOrderMPID{
		StockLocate:    binary.BigEndian.Uint16(b[1:3]),
		TrackingNumber: binary.BigEndian.Uint16(b[3:5]),
		TimestampNs:    readUint48(b[5:11]),
		OrderRef:       binary.BigEndian.Uint64(b[11:19]),
		BuySell:        b[19],
		Shares:         binary.BigEndian.Uint32(b[20:24]),
		Stock:          trimStock(b[24:32]),
		PriceRaw:       binary.BigEndian.Uint32(b[32:36]),
		Attribution:    trimStock(b[36:40]),
	}, nil
}

// OrderExecuted ('E'): shares of a resting order executed at the order's price.
// Layout: type(1) stockLocate(2) trackingNumber(2) timestamp(6) orderRef(8)
//
//	executedShares(4) matchNumber(8).
type OrderExecuted struct {
	StockLocate    uint16
	TrackingNumber uint16
	TimestampNs    int64
	OrderRef       uint64
	ExecutedShares uint32
	MatchNumber    uint64
}

func (m OrderExecuted) Type() byte       { return 'E' }
func (m OrderExecuted) Timestamp() int64 { return m.TimestampNs }

func decodeOrderExecuted(b []byte) (Message, error) {
	if err := checkLen(b, 31, "OrderExecuted"); err != nil {
		return nil, err
	}
	return OrderExecuted{
		StockLocate:    binary.BigEndian.Uint16(b[1:3]),
		TrackingNumber: binary.BigEndian.Uint16(b[3:5]),
		TimestampNs:    readUint48(b[5:11]),
		OrderRef:       binary.BigEndian.Uint64(b[11:19]),
		ExecutedShares: binary.BigEndian.Uint32(b[19:23]),
		MatchNumber:    binary.BigEndian.Uint64(b[23:31]),
	}, nil
}

// OrderExecutedWithPrice ('C'): like 'E' but the execution occurred at a price
// different from the order's display price (e.g. hidden price improvement).
// Layout: 'E' fields... then printable(1 'Y'/'N') executionPrice(4).
type OrderExecutedWithPrice struct {
	StockLocate       uint16
	TrackingNumber    uint16
	TimestampNs       int64
	OrderRef          uint64
	ExecutedShares    uint32
	MatchNumber       uint64
	Printable         byte   // 'Y' or 'N'
	ExecutionPriceRaw uint32 // 1/10000 dollar
}

func (m OrderExecutedWithPrice) Type() byte       { return 'C' }
func (m OrderExecutedWithPrice) Timestamp() int64 { return m.TimestampNs }

func decodeOrderExecutedWithPrice(b []byte) (Message, error) {
	if err := checkLen(b, 36, "OrderExecutedWithPrice"); err != nil {
		return nil, err
	}
	return OrderExecutedWithPrice{
		StockLocate:       binary.BigEndian.Uint16(b[1:3]),
		TrackingNumber:    binary.BigEndian.Uint16(b[3:5]),
		TimestampNs:       readUint48(b[5:11]),
		OrderRef:          binary.BigEndian.Uint64(b[11:19]),
		ExecutedShares:    binary.BigEndian.Uint32(b[19:23]),
		MatchNumber:       binary.BigEndian.Uint64(b[23:31]),
		Printable:         b[31],
		ExecutionPriceRaw: binary.BigEndian.Uint32(b[32:36]),
	}, nil
}

// OrderCancel ('X'): a partial cancel — cancelledShares removed from a resting
// order. Layout: type(1) stockLocate(2) trackingNumber(2) timestamp(6)
// orderRef(8) cancelledShares(4).
type OrderCancel struct {
	StockLocate     uint16
	TrackingNumber  uint16
	TimestampNs     int64
	OrderRef        uint64
	CancelledShares uint32
}

func (m OrderCancel) Type() byte       { return 'X' }
func (m OrderCancel) Timestamp() int64 { return m.TimestampNs }

func decodeOrderCancel(b []byte) (Message, error) {
	if err := checkLen(b, 23, "OrderCancel"); err != nil {
		return nil, err
	}
	return OrderCancel{
		StockLocate:     binary.BigEndian.Uint16(b[1:3]),
		TrackingNumber:  binary.BigEndian.Uint16(b[3:5]),
		TimestampNs:     readUint48(b[5:11]),
		OrderRef:        binary.BigEndian.Uint64(b[11:19]),
		CancelledShares: binary.BigEndian.Uint32(b[19:23]),
	}, nil
}

// OrderDelete ('D'): the entire resting order is removed from the book.
// Layout: type(1) stockLocate(2) trackingNumber(2) timestamp(6) orderRef(8).
type OrderDelete struct {
	StockLocate    uint16
	TrackingNumber uint16
	TimestampNs    int64
	OrderRef       uint64
}

func (m OrderDelete) Type() byte       { return 'D' }
func (m OrderDelete) Timestamp() int64 { return m.TimestampNs }

func decodeOrderDelete(b []byte) (Message, error) {
	if err := checkLen(b, 19, "OrderDelete"); err != nil {
		return nil, err
	}
	return OrderDelete{
		StockLocate:    binary.BigEndian.Uint16(b[1:3]),
		TrackingNumber: binary.BigEndian.Uint16(b[3:5]),
		TimestampNs:    readUint48(b[5:11]),
		OrderRef:       binary.BigEndian.Uint64(b[11:19]),
	}, nil
}

// OrderReplace ('U'): cancel an existing order and replace it with a new one
// (new order ref, shares, price). Layout: type(1) stockLocate(2)
// trackingNumber(2) timestamp(6) origOrderRef(8) newOrderRef(8) shares(4)
// price(4).
type OrderReplace struct {
	StockLocate    uint16
	TrackingNumber uint16
	TimestampNs    int64
	OrigOrderRef   uint64
	NewOrderRef    uint64
	Shares         uint32
	PriceRaw       uint32
}

func (m OrderReplace) Type() byte       { return 'U' }
func (m OrderReplace) Timestamp() int64 { return m.TimestampNs }

func decodeOrderReplace(b []byte) (Message, error) {
	if err := checkLen(b, 35, "OrderReplace"); err != nil {
		return nil, err
	}
	return OrderReplace{
		StockLocate:    binary.BigEndian.Uint16(b[1:3]),
		TrackingNumber: binary.BigEndian.Uint16(b[3:5]),
		TimestampNs:    readUint48(b[5:11]),
		OrigOrderRef:   binary.BigEndian.Uint64(b[11:19]),
		NewOrderRef:    binary.BigEndian.Uint64(b[19:27]),
		Shares:         binary.BigEndian.Uint32(b[27:31]),
		PriceRaw:       binary.BigEndian.Uint32(b[31:35]),
	}, nil
}

// TradeNonCross ('P'): a trade for a non-displayable (hidden) order; it carries
// full trade details since there is no visible resting order to reference.
// Layout: type(1) stockLocate(2) trackingNumber(2) timestamp(6) orderRef(8)
// buySell(1) shares(4) stock(8) price(4) matchNumber(8).
type TradeNonCross struct {
	StockLocate    uint16
	TrackingNumber uint16
	TimestampNs    int64
	OrderRef       uint64
	BuySell        byte
	Shares         uint32
	Stock          string
	PriceRaw       uint32
	MatchNumber    uint64
}

func (m TradeNonCross) Type() byte       { return 'P' }
func (m TradeNonCross) Timestamp() int64 { return m.TimestampNs }

func decodeTradeNonCross(b []byte) (Message, error) {
	if err := checkLen(b, 44, "TradeNonCross"); err != nil {
		return nil, err
	}
	return TradeNonCross{
		StockLocate:    binary.BigEndian.Uint16(b[1:3]),
		TrackingNumber: binary.BigEndian.Uint16(b[3:5]),
		TimestampNs:    readUint48(b[5:11]),
		OrderRef:       binary.BigEndian.Uint64(b[11:19]),
		BuySell:        b[19],
		Shares:         binary.BigEndian.Uint32(b[20:24]),
		Stock:          trimStock(b[24:32]),
		PriceRaw:       binary.BigEndian.Uint32(b[32:36]),
		MatchNumber:    binary.BigEndian.Uint64(b[36:44]),
	}, nil
}

// trimStock decodes an ITCH alphanumeric field (ASCII, right-padded with
// spaces) into a string with trailing spaces removed.
func trimStock(b []byte) string {
	end := len(b)
	for end > 0 && b[end-1] == ' ' {
		end--
	}
	return string(b[:end])
}
