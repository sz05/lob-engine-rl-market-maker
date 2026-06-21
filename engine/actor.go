package engine

import "time"

// Status is the outcome of a placed order, reported back to the caller.
type Status uint8

const (
	StatusResting   Status = iota // order rests in the book (no or partial fill)
	StatusFilled                  // completely filled
	StatusPartial                 // partially filled, remainder rests
	StatusCancelled               // Market/IOC remainder dropped
	StatusRejected                // PostOnly crossed, or FOK could not fully fill
	StatusCancelOK                // cancel command succeeded
	StatusNotFound                // cancel command: order not in book
)

func (s Status) String() string {
	switch s {
	case StatusResting:
		return "resting"
	case StatusFilled:
		return "filled"
	case StatusPartial:
		return "partial"
	case StatusCancelled:
		return "cancelled"
	case StatusRejected:
		return "rejected"
	case StatusCancelOK:
		return "cancelled"
	case StatusNotFound:
		return "not_found"
	}
	return "unknown"
}

// Result is returned by Submit/Cancel.
type Result struct {
	OrderID uint64
	Status  Status
	Filled  uint64
	Trades  []*Trade
}

// BookSnapshot is a race-free view of the book, produced on the actor goroutine.
type BookSnapshot struct {
	Symbol    string
	Bids      []Level
	Asks      []Level
	LastTrade uint64
	HasLast   bool
	Spread    uint64
	HasSpread bool
}

const tradeHistoryCap = 1000

type command struct {
	fn func() // executed on the actor goroutine
}

// BookActor owns exactly one OrderBook. Only its run goroutine ever touches the
// book, so the matching hot path needs no locks (Actor model). Commands arrive on a
// buffered channel; a full channel applies backpressure to submitters.
type BookActor struct {
	book      *OrderBook
	cmdCh     chan command
	nextID    uint64
	lastTrade uint64
	hasLast   bool
	history   []*Trade // recent trades, oldest-first, capped at tradeHistoryCap
}

func NewBookActor(symbol string) *BookActor {
	return &BookActor{
		book:  NewOrderBook(symbol),
		cmdCh: make(chan command, 10000),
	}
}

// Start launches the single owning goroutine.
func (a *BookActor) Start() {
	go a.run()
}

// Stop closes the command channel; run drains and exits.
func (a *BookActor) Stop() {
	close(a.cmdCh)
}

func (a *BookActor) run() {
	for cmd := range a.cmdCh {
		cmd.fn()
	}
}

// place assigns an ID + timestamp, matches, records history, and classifies the result.
func (a *BookActor) place(o *Order) Result {
	a.nextID++
	o.OrderID = a.nextID
	o.Timestamp = time.Now().UnixNano()
	o.Filled = 0

	trades := a.book.Match(o)
	if len(trades) > 0 {
		last := trades[len(trades)-1]
		a.lastTrade = last.Price
		a.hasLast = true
		a.record(trades)
	}

	res := Result{OrderID: o.OrderID, Filled: o.Filled, Trades: trades}
	_, resting := a.book.OrderIndex[o.OrderID]
	switch {
	case o.IsFilled():
		res.Status = StatusFilled
	case resting && len(trades) > 0:
		res.Status = StatusPartial
	case resting:
		res.Status = StatusResting
	case o.Type == PostOnly || o.Type == FOK:
		res.Status = StatusRejected
	default:
		res.Status = StatusCancelled // Market/IOC remainder dropped
	}
	return res
}

func (a *BookActor) record(trades []*Trade) {
	a.history = append(a.history, trades...)
	if len(a.history) > tradeHistoryCap {
		a.history = a.history[len(a.history)-tradeHistoryCap:]
	}
}

func (a *BookActor) snapshot(n int) BookSnapshot {
	bids, asks := a.book.Depth(n)
	sp, hasSp := a.book.Spread()
	return BookSnapshot{
		Symbol:    a.book.Symbol,
		Bids:      bids,
		Asks:      asks,
		LastTrade: a.lastTrade,
		HasLast:   a.hasLast,
		Spread:    sp,
		HasSpread: hasSp,
	}
}

// Submit places an order and blocks for the result.
func (a *BookActor) Submit(o *Order) Result {
	reply := make(chan Result, 1)
	a.cmdCh <- command{fn: func() { reply <- a.place(o) }}
	return <-reply
}

// Cancel removes a resting order by ID and blocks for the result.
func (a *BookActor) Cancel(orderID uint64) Result {
	reply := make(chan Result, 1)
	a.cmdCh <- command{fn: func() {
		ok := a.book.removeFromBook(orderID)
		st := StatusCancelOK
		if !ok {
			st = StatusNotFound
		}
		reply <- Result{OrderID: orderID, Status: st}
	}}
	return <-reply
}

// Snapshot returns a depth snapshot (n levels per side), computed on the actor goroutine.
func (a *BookActor) Snapshot(n int) BookSnapshot {
	reply := make(chan BookSnapshot, 1)
	a.cmdCh <- command{fn: func() { reply <- a.snapshot(n) }}
	return <-reply
}

// RecentTrades returns up to limit trades, newest first.
func (a *BookActor) RecentTrades(limit int) []Trade {
	reply := make(chan []Trade, 1)
	a.cmdCh <- command{fn: func() {
		out := make([]Trade, 0, limit)
		for i := len(a.history) - 1; i >= 0 && len(out) < limit; i-- {
			out = append(out, *a.history[i])
		}
		reply <- out
	}}
	return <-reply
}
