package feed

import (
	"bytes"
	"encoding/binary"
	"io"
	"testing"
)

// be helpers build big-endian byte fields for hand-assembling ITCH messages.
func be16(v uint16) []byte {
	b := make([]byte, 2)
	binary.BigEndian.PutUint16(b, v)
	return b
}

func be32(v uint32) []byte {
	b := make([]byte, 4)
	binary.BigEndian.PutUint32(b, v)
	return b
}

func be64(v uint64) []byte {
	b := make([]byte, 8)
	binary.BigEndian.PutUint64(b, v)
	return b
}

// be48 encodes a 6-byte big-endian timestamp.
func be48(v int64) []byte {
	return []byte{
		byte(v >> 40), byte(v >> 32), byte(v >> 24),
		byte(v >> 16), byte(v >> 8), byte(v),
	}
}

// stock8 right-pads a symbol to the 8-byte ITCH alphanumeric field.
func stock8(s string) []byte {
	b := make([]byte, 8)
	for i := range b {
		b[i] = ' '
	}
	copy(b, s)
	return b
}

// frame prepends the 2-byte big-endian length prefix to a message body.
func frame(body []byte) []byte {
	out := be16(uint16(len(body)))
	return append(out, body...)
}

// buildAddOrder assembles a canonical 'A' message body.
func buildAddOrder() []byte {
	var b []byte
	b = append(b, 'A')                // type
	b = append(b, be16(7)...)         // stockLocate
	b = append(b, be16(42)...)        // trackingNumber
	b = append(b, be48(123456789)...) // timestamp
	b = append(b, be64(9999)...)      // orderRef
	b = append(b, 'B')                // buySell
	b = append(b, be32(100)...)       // shares
	b = append(b, stock8("AAPL")...)  // stock
	b = append(b, be32(1502500)...)   // price = $150.25 in 1/10000
	return b
}

// buildOrderExecuted assembles a canonical 'E' message body.
func buildOrderExecuted() []byte {
	var b []byte
	b = append(b, 'E')                // type
	b = append(b, be16(7)...)         // stockLocate
	b = append(b, be16(42)...)        // trackingNumber
	b = append(b, be48(987654321)...) // timestamp
	b = append(b, be64(9999)...)      // orderRef
	b = append(b, be32(60)...)        // executedShares
	b = append(b, be64(555)...)       // matchNumber
	return b
}

func TestParseAddOrder(t *testing.T) {
	p := NewParser(bytes.NewReader(frame(buildAddOrder())))
	msg, err := p.Next()
	if err != nil {
		t.Fatalf("Next: %v", err)
	}
	ao, ok := msg.(AddOrder)
	if !ok {
		t.Fatalf("got %T, want AddOrder", msg)
	}
	tests := []struct {
		name string
		got  any
		want any
	}{
		{"Type", ao.Type(), byte('A')},
		{"StockLocate", ao.StockLocate, uint16(7)},
		{"TrackingNumber", ao.TrackingNumber, uint16(42)},
		{"Timestamp", ao.Timestamp(), int64(123456789)},
		{"OrderRef", ao.OrderRef, uint64(9999)},
		{"BuySell", ao.BuySell, byte('B')},
		{"Shares", ao.Shares, uint32(100)},
		{"Stock", ao.Stock, "AAPL"},
		{"PriceRaw", ao.PriceRaw, uint32(1502500)},
		{"PriceCents", PriceToCents(ao.PriceRaw), uint64(15025)},
	}
	for _, tc := range tests {
		if tc.got != tc.want {
			t.Errorf("%s = %v, want %v", tc.name, tc.got, tc.want)
		}
	}
}

func TestParseOrderExecuted(t *testing.T) {
	p := NewParser(bytes.NewReader(frame(buildOrderExecuted())))
	msg, err := p.Next()
	if err != nil {
		t.Fatalf("Next: %v", err)
	}
	oe, ok := msg.(OrderExecuted)
	if !ok {
		t.Fatalf("got %T, want OrderExecuted", msg)
	}
	tests := []struct {
		name string
		got  any
		want any
	}{
		{"Type", oe.Type(), byte('E')},
		{"StockLocate", oe.StockLocate, uint16(7)},
		{"TrackingNumber", oe.TrackingNumber, uint16(42)},
		{"Timestamp", oe.Timestamp(), int64(987654321)},
		{"OrderRef", oe.OrderRef, uint64(9999)},
		{"ExecutedShares", oe.ExecutedShares, uint32(60)},
		{"MatchNumber", oe.MatchNumber, uint64(555)},
	}
	for _, tc := range tests {
		if tc.got != tc.want {
			t.Errorf("%s = %v, want %v", tc.name, tc.got, tc.want)
		}
	}
}

// TestFramingTwoMessages verifies the 2-byte length framing correctly delimits
// two concatenated messages of different lengths in one stream.
func TestFramingTwoMessages(t *testing.T) {
	var stream []byte
	stream = append(stream, frame(buildAddOrder())...)
	stream = append(stream, frame(buildOrderExecuted())...)

	p := NewParser(bytes.NewReader(stream))

	m1, err := p.Next()
	if err != nil {
		t.Fatalf("first Next: %v", err)
	}
	if _, ok := m1.(AddOrder); !ok {
		t.Fatalf("first message: got %T, want AddOrder", m1)
	}

	m2, err := p.Next()
	if err != nil {
		t.Fatalf("second Next: %v", err)
	}
	oe, ok := m2.(OrderExecuted)
	if !ok {
		t.Fatalf("second message: got %T, want OrderExecuted", m2)
	}
	if oe.OrderRef != 9999 || oe.ExecutedShares != 60 {
		t.Errorf("second message decoded wrong: %+v", oe)
	}

	// Third read must be a clean EOF at the message boundary.
	if _, err := p.Next(); err != io.EOF {
		t.Fatalf("third Next: got %v, want io.EOF", err)
	}
}

func TestPriceToCents(t *testing.T) {
	tests := []struct {
		name string
		raw  uint32
		want uint64
	}{
		{"exact dollar", 1500000, 15000},         // $150.00
		{"with cents", 1502500, 15025},           // $150.25
		{"truncates sub-cent", 1502549, 15025},   // $150.2549 -> $150.25 (drops 0.0049)
		{"truncates just under", 1502599, 15025}, // $150.2599 -> $150.25
		{"zero", 0, 0},
		{"one ten-thousandth", 1, 0},         // $0.0001 -> $0.00 (truncated)
		{"one cent", 100, 1},                 // $0.01
		{"max uint32", 4294967295, 42949672}, // 4294967295/100
	}
	for _, tc := range tests {
		if got := PriceToCents(tc.raw); got != tc.want {
			t.Errorf("%s: PriceToCents(%d) = %d, want %d", tc.name, tc.raw, got, tc.want)
		}
	}
}

// TestUnknownMessage verifies an unmodeled type is skipped (body consumed) and
// returned as Unknown rather than erroring, keeping the stream aligned.
func TestUnknownMessage(t *testing.T) {
	// 'Z' is not modeled. Body: type(1) + 5 arbitrary payload bytes.
	unknownBody := []byte{'Z', 1, 2, 3, 4, 5}
	var stream []byte
	stream = append(stream, frame(unknownBody)...)
	stream = append(stream, frame(buildAddOrder())...) // must still parse after skip

	p := NewParser(bytes.NewReader(stream))

	m1, err := p.Next()
	if err != nil {
		t.Fatalf("first Next: %v", err)
	}
	u, ok := m1.(Unknown)
	if !ok {
		t.Fatalf("got %T, want Unknown", m1)
	}
	if u.Type() != 'Z' {
		t.Errorf("Unknown.Type = %q, want 'Z'", u.Type())
	}
	if u.Timestamp() != 0 {
		t.Errorf("Unknown.Timestamp = %d, want 0", u.Timestamp())
	}

	// Stream stayed aligned: the following AddOrder decodes cleanly.
	m2, err := p.Next()
	if err != nil {
		t.Fatalf("second Next: %v", err)
	}
	if _, ok := m2.(AddOrder); !ok {
		t.Fatalf("after Unknown: got %T, want AddOrder", m2)
	}
}

// TestTruncatedBody verifies a frame promising more bytes than present yields
// io.ErrUnexpectedEOF rather than a silent clean EOF.
func TestTruncatedBody(t *testing.T) {
	// Length prefix says 36, but only 10 body bytes follow.
	stream := append(be16(36), make([]byte, 10)...)
	p := NewParser(bytes.NewReader(stream))
	if _, err := p.Next(); err != io.ErrUnexpectedEOF {
		t.Fatalf("got %v, want io.ErrUnexpectedEOF", err)
	}
}

// TestAllModeledTypesDecode smoke-tests that every modeled type decodes to its
// expected concrete type with a correctly framed minimal body.
func TestAllModeledTypesDecode(t *testing.T) {
	mk := func(msgType byte, size int) []byte {
		b := make([]byte, size)
		b[0] = msgType
		return b
	}
	cases := []struct {
		name string
		body []byte
		want byte
	}{
		{"SystemEvent", mk('S', 12), 'S'},
		{"AddOrder", mk('A', 36), 'A'},
		{"AddOrderMPID", mk('F', 40), 'F'},
		{"OrderExecuted", mk('E', 31), 'E'},
		{"OrderExecutedWithPrice", mk('C', 36), 'C'},
		{"OrderCancel", mk('X', 23), 'X'},
		{"OrderDelete", mk('D', 19), 'D'},
		{"OrderReplace", mk('U', 35), 'U'},
		{"TradeNonCross", mk('P', 44), 'P'},
	}
	for _, tc := range cases {
		p := NewParser(bytes.NewReader(frame(tc.body)))
		msg, err := p.Next()
		if err != nil {
			t.Errorf("%s: Next: %v", tc.name, err)
			continue
		}
		if msg.Type() != tc.want {
			t.Errorf("%s: Type = %q, want %q", tc.name, msg.Type(), tc.want)
		}
	}
}

// TestTradeNonCrossFields spot-checks the widest modeled layout end to end.
func TestTradeNonCrossFields(t *testing.T) {
	var b []byte
	b = append(b, 'P')
	b = append(b, be16(3)...)
	b = append(b, be16(9)...)
	b = append(b, be48(111)...)
	b = append(b, be64(7)...)
	b = append(b, 'S')
	b = append(b, be32(250)...)
	b = append(b, stock8("MSFT")...)
	b = append(b, be32(3005000)...) // $300.50
	b = append(b, be64(4242)...)

	p := NewParser(bytes.NewReader(frame(b)))
	msg, err := p.Next()
	if err != nil {
		t.Fatalf("Next: %v", err)
	}
	tnc := msg.(TradeNonCross)
	if tnc.Stock != "MSFT" || tnc.BuySell != 'S' || tnc.Shares != 250 ||
		tnc.MatchNumber != 4242 || PriceToCents(tnc.PriceRaw) != 30050 {
		t.Errorf("TradeNonCross decoded wrong: %+v", tnc)
	}
}
