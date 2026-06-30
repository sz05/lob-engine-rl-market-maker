import {
  Card,
  CardContent,
  Typography,
  Table,
  TableBody,
  TableCell,
  TableHead,
  TableRow,
  Box,
} from '@mui/material'
import type { Book } from './api'

interface Props {
  book: Book | null
}

const RED = '#d32f2f'
const GREEN = '#2e7d32'

export default function OrderBook({ book }: Props) {
  // asks displayed descending so best (lowest) ask sits just above the spread
  const asks = book ? [...book.asks].sort((a, b) => b.price - a.price) : []
  // bids descending (best/highest first)
  const bids = book ? [...book.bids].sort((a, b) => b.price - a.price) : []

  return (
    <Card>
      <CardContent>
        <Typography variant="h6" gutterBottom>
          Order Book {book ? `— ${book.symbol}` : ''}
        </Typography>
        <Table size="small">
          <TableHead>
            <TableRow>
              <TableCell>Price</TableCell>
              <TableCell align="right">Volume</TableCell>
            </TableRow>
          </TableHead>
          <TableBody>
            {asks.map((l, i) => (
              <TableRow key={`a-${i}`}>
                <TableCell sx={{ color: RED }}>{l.price.toFixed(2)}</TableCell>
                <TableCell align="right" sx={{ color: RED }}>
                  {l.volume}
                </TableCell>
              </TableRow>
            ))}
          </TableBody>
        </Table>

        <Box
          sx={{
            display: 'flex',
            justifyContent: 'space-between',
            py: 1,
            px: 1,
            my: 0.5,
            bgcolor: 'action.hover',
            borderRadius: 1,
            fontSize: 14,
          }}
        >
          <span>
            Spread: <b>{book ? book.spread.toFixed(2) : '—'}</b>
          </span>
          <span>
            Last:{' '}
            <b>{book && book.lastTrade != null ? book.lastTrade.toFixed(2) : '—'}</b>
          </span>
        </Box>

        <Table size="small">
          <TableBody>
            {bids.map((l, i) => (
              <TableRow key={`b-${i}`}>
                <TableCell sx={{ color: GREEN }}>{l.price.toFixed(2)}</TableCell>
                <TableCell align="right" sx={{ color: GREEN }}>
                  {l.volume}
                </TableCell>
              </TableRow>
            ))}
          </TableBody>
        </Table>
      </CardContent>
    </Card>
  )
}
