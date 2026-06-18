package engine

import "testing"

func makeOrder(id, qty uint64) *Order {
	return &Order{OrderID: id, Quantity: qty}
}

func TestEnqueue(t *testing.T) {
	pl := newPriceLevel()
	o1 := makeOrder(1, 100)
	o2 := makeOrder(2, 50)
	o3 := makeOrder(3, 200)

	pl.Enqueue(o1)
	pl.Enqueue(o2)
	pl.Enqueue(o3)

	if got := pl.Len(); got != 3 {
		t.Errorf("Len() = %d, want 3", got)
	}
	if got := pl.TotalVolume; got != 350 {
		t.Errorf("TotalVolume = %d, want 350", got)
	}
	if got := pl.Front(); got != o1 {
		t.Errorf("Front() = %v, want o1", got)
	}
}

func TestCancelUnknownID(t *testing.T) {
	pl := newPriceLevel()
	pl.Enqueue(makeOrder(1, 100))

	if got := pl.Cancel(999); got != false {
		t.Errorf("Cancel(unknown) = %v, want false", got)
	}
	if got := pl.Len(); got != 1 {
		t.Errorf("Len() after failed cancel = %d, want 1", got)
	}
}

func TestCancelHead(t *testing.T) {
	pl := newPriceLevel()
	o1 := makeOrder(1, 100)
	o2 := makeOrder(2, 50)
	o3 := makeOrder(3, 200)
	pl.Enqueue(o1)
	pl.Enqueue(o2)
	pl.Enqueue(o3)

	if got := pl.Cancel(1); !got {
		t.Fatal("Cancel(head) returned false")
	}
	if got := pl.Front(); got != o2 {
		t.Errorf("Front() after head cancel = %v, want o2", got)
	}
	if pl.head.prev != nil {
		t.Errorf("new head.prev = %v, want nil", pl.head.prev)
	}
	if got := pl.TotalVolume; got != 250 {
		t.Errorf("TotalVolume = %d, want 250", got)
	}
	if got := pl.Len(); got != 2 {
		t.Errorf("Len() = %d, want 2", got)
	}
}

func TestCancelTail(t *testing.T) {
	pl := newPriceLevel()
	o1 := makeOrder(1, 100)
	o2 := makeOrder(2, 50)
	o3 := makeOrder(3, 200)
	pl.Enqueue(o1)
	pl.Enqueue(o2)
	pl.Enqueue(o3)

	if got := pl.Cancel(3); !got {
		t.Fatal("Cancel(tail) returned false")
	}
	if pl.tail.order != o2 {
		t.Errorf("tail after cancel = %v, want o2", pl.tail.order)
	}
	if pl.tail.next != nil {
		t.Errorf("new tail.next = %v, want nil", pl.tail.next)
	}
	if got := pl.TotalVolume; got != 150 {
		t.Errorf("TotalVolume = %d, want 150", got)
	}
}

func TestCancelMiddle(t *testing.T) {
	pl := newPriceLevel()
	o1 := makeOrder(1, 100)
	o2 := makeOrder(2, 50)
	o3 := makeOrder(3, 200)
	pl.Enqueue(o1)
	pl.Enqueue(o2)
	pl.Enqueue(o3)

	if got := pl.Cancel(2); !got {
		t.Fatal("Cancel(middle) returned false")
	}
	if pl.head.next.order != o3 {
		t.Errorf("head.next after middle cancel = %v, want o3", pl.head.next.order)
	}
	if pl.tail.prev.order != o1 {
		t.Errorf("tail.prev after middle cancel = %v, want o1", pl.tail.prev.order)
	}
	if got := pl.Len(); got != 2 {
		t.Errorf("Len() = %d, want 2", got)
	}
}

func TestCancelOnlyNode(t *testing.T) {
	pl := newPriceLevel()
	pl.Enqueue(makeOrder(1, 100))

	if got := pl.Cancel(1); !got {
		t.Fatal("Cancel(only node) returned false")
	}
	if pl.head != nil {
		t.Errorf("head = %v, want nil", pl.head)
	}
	if pl.tail != nil {
		t.Errorf("tail = %v, want nil", pl.tail)
	}
	if got := pl.Len(); got != 0 {
		t.Errorf("Len() = %d, want 0", got)
	}
	if got := pl.TotalVolume; got != 0 {
		t.Errorf("TotalVolume = %d, want 0", got)
	}
}
