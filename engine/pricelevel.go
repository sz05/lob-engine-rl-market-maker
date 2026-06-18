package engine

type listNode struct {
	order *Order
	prev *listNode
	next *listNode
}

type PriceLevel struct {
	head *listNode
	tail *listNode
	index map[uint64]*listNode
	TotalVolume uint64
}

func newPriceLevel() *PriceLevel{
	return &PriceLevel{
		index: make(map[uint64]*listNode),
	}
}

func (p *PriceLevel) Enqueue (o *Order)  {
	node := &listNode{order: o}
	p.index[o.OrderID] = node
	p.TotalVolume += o.Remaining()
	if p.head == nil{
		p.head = node
		p.tail = node
		return 
	} 
	node.prev = p.tail
	p.tail.next = node
	p.tail = node 
	
}

func (p *PriceLevel) Cancel (orderId uint64) bool {
	node,ok := p.index[orderId] 
	if !ok {
		return false
	}	
	
	if p.head == node && p.tail == node  {
		p.head = nil
		p.tail = nil
	} else if p.head == node {
		p.head = p.head.next
		p.head.prev = nil
	} else if p.tail == node {
		p.tail = p.tail.prev
		p.tail.next = nil
	} else {
		node.prev.next = node.next
		node.next.prev = node.prev
	}
	
	delete(p.index, orderId)
	p.TotalVolume -= node.order.Remaining()
	return true
}

func (p *PriceLevel) Front() *Order{
	if p.head != nil {
		return p.head.order
	}
	return nil
}

func (p *PriceLevel) Len() int {
	return len(p.index)
}