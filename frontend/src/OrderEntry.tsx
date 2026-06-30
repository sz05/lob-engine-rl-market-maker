import { useState } from 'react'
import {
  Card,
  CardContent,
  Typography,
  ToggleButton,
  ToggleButtonGroup,
  Select,
  MenuItem,
  TextField,
  Button,
  Stack,
  FormControl,
  InputLabel,
} from '@mui/material'
import { placeOrder } from './api'
import type { Side, OrderType, PlaceOrderResponse } from './api'

interface Props {
  symbol: string
  onResult: (msg: string, ok: boolean) => void
}

export default function OrderEntry({ symbol, onResult }: Props) {
  const [side, setSide] = useState<Side>('buy')
  const [type, setType] = useState<OrderType>('limit')
  const [price, setPrice] = useState('150.00')
  const [quantity, setQuantity] = useState('100')
  const [submitting, setSubmitting] = useState(false)

  const isMarket = type === 'market'

  async function submit() {
    setSubmitting(true)
    try {
      const res: PlaceOrderResponse = await placeOrder({
        symbol,
        side,
        type,
        price: isMarket ? 0 : Number(price),
        quantity: Number(quantity),
      })
      const fills = res.trades.reduce((s, t) => s + t.quantity, 0)
      onResult(
        `Order #${res.orderId} ${res.status} — filled ${res.filled}` +
          (res.trades.length ? ` (${res.trades.length} trades, ${fills} qty)` : ''),
        res.status !== 'rejected',
      )
    } catch (e) {
      onResult(`Order failed: ${(e as Error).message}`, false)
    } finally {
      setSubmitting(false)
    }
  }

  return (
    <Card>
      <CardContent>
        <Typography variant="h6" gutterBottom>
          Place Order
        </Typography>
        <Stack spacing={2}>
          <ToggleButtonGroup
            exclusive
            fullWidth
            value={side}
            onChange={(_, v) => v && setSide(v)}
          >
            <ToggleButton value="buy" color="success">
              Buy
            </ToggleButton>
            <ToggleButton value="sell" color="error">
              Sell
            </ToggleButton>
          </ToggleButtonGroup>

          <FormControl fullWidth size="small">
            <InputLabel>Type</InputLabel>
            <Select
              label="Type"
              value={type}
              onChange={(e) => setType(e.target.value as OrderType)}
            >
              <MenuItem value="limit">Limit</MenuItem>
              <MenuItem value="market">Market</MenuItem>
              <MenuItem value="ioc">IOC</MenuItem>
              <MenuItem value="fok">FOK</MenuItem>
            </Select>
          </FormControl>

          <TextField
            label="Price"
            type="number"
            size="small"
            fullWidth
            value={price}
            disabled={isMarket}
            onChange={(e) => setPrice(e.target.value)}
          />

          <TextField
            label="Quantity"
            type="number"
            size="small"
            fullWidth
            value={quantity}
            onChange={(e) => setQuantity(e.target.value)}
          />

          <Button
            variant="contained"
            color={side === 'buy' ? 'success' : 'error'}
            disabled={submitting || !quantity}
            onClick={submit}
          >
            {submitting ? 'Submitting…' : `${side === 'buy' ? 'Buy' : 'Sell'} ${symbol}`}
          </Button>
        </Stack>
      </CardContent>
    </Card>
  )
}
