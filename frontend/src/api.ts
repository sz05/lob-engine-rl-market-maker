export type Side = 'buy' | 'sell'
export type OrderType = 'limit' | 'market' | 'ioc' | 'fok'
export type OrderStatus =
  | 'resting'
  | 'filled'
  | 'partial'
  | 'cancelled'
  | 'rejected'

export interface BookLevel {
  price: number
  volume: number
}

export interface Book {
  symbol: string
  bids: BookLevel[]
  asks: BookLevel[]
  lastTrade: number | null
  spread: number
}

export interface TradeFill {
  price: number
  quantity: number
}

export interface PlaceOrderRequest {
  symbol: string
  side: Side
  type: OrderType
  price: number
  quantity: number
}

export interface PlaceOrderResponse {
  orderId: number
  status: OrderStatus
  filled: number
  trades: TradeFill[]
}

export interface Trade {
  price: number
  quantity: number
  takerSide: Side
  timestamp: number
}

export interface CancelResponse {
  cancelled: boolean
}

async function json<T>(res: Response): Promise<T> {
  if (!res.ok) {
    throw new Error(`HTTP ${res.status}: ${res.statusText}`)
  }
  return res.json() as Promise<T>
}

export async function getSymbols(): Promise<string[]> {
  return json<string[]>(await fetch('/api/symbols'))
}

export async function getBook(symbol: string, depth = 10): Promise<Book> {
  return json<Book>(await fetch(`/api/book/${symbol}?depth=${depth}`))
}

export async function getTrades(symbol: string, limit = 50): Promise<Trade[]> {
  return json<Trade[]>(await fetch(`/api/trades/${symbol}?limit=${limit}`))
}

export async function placeOrder(
  req: PlaceOrderRequest,
): Promise<PlaceOrderResponse> {
  return json<PlaceOrderResponse>(
    await fetch('/api/orders', {
      method: 'POST',
      headers: { 'Content-Type': 'application/json' },
      body: JSON.stringify(req),
    }),
  )
}

export async function cancelOrder(
  id: number,
  symbol: string,
): Promise<CancelResponse> {
  return json<CancelResponse>(
    await fetch(`/api/orders/${id}?symbol=${symbol}`, { method: 'DELETE' }),
  )
}
