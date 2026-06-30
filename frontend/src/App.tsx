import { useEffect, useState } from 'react'
import {
  AppBar,
  Toolbar,
  Typography,
  Select,
  MenuItem,
  Box,
  Grid,
  Snackbar,
  Alert,
  CssBaseline,
} from '@mui/material'
import OrderEntry from './OrderEntry'
import OrderBook from './OrderBook'
import Trades from './Trades'
import { getSymbols, getBook, getTrades } from './api'
import type { Book, Trade } from './api'

const POLL_MS = 1000

export default function App() {
  const [symbols, setSymbols] = useState<string[]>([])
  const [symbol, setSymbol] = useState('')
  const [book, setBook] = useState<Book | null>(null)
  const [trades, setTrades] = useState<Trade[]>([])
  const [snack, setSnack] = useState<{ msg: string; ok: boolean } | null>(null)

  // load symbols once
  useEffect(() => {
    getSymbols()
      .then((s) => {
        setSymbols(s)
        if (s.length) setSymbol((cur) => cur || s[0])
      })
      .catch((e) => setSnack({ msg: `Failed to load symbols: ${e.message}`, ok: false }))
  }, [])

  // poll book + trades for active symbol
  useEffect(() => {
    if (!symbol) return
    let alive = true

    const tick = async () => {
      try {
        const [b, t] = await Promise.all([
          getBook(symbol),
          getTrades(symbol),
        ])
        if (alive) {
          setBook(b)
          setTrades(t)
        }
      } catch {
        // swallow transient poll errors
      }
    }

    tick()
    const id = setInterval(tick, POLL_MS)
    return () => {
      alive = false
      clearInterval(id)
    }
  }, [symbol])

  return (
    <>
      <CssBaseline />
      <AppBar position="static">
        <Toolbar sx={{ gap: 2 }}>
          <Typography variant="h6" sx={{ flexGrow: 1 }}>
            LOB Trading Engine
          </Typography>
          <Select
            size="small"
            value={symbol}
            onChange={(e) => setSymbol(e.target.value)}
            sx={{ bgcolor: 'background.paper', minWidth: 120 }}
          >
            {symbols.map((s) => (
              <MenuItem key={s} value={s}>
                {s}
              </MenuItem>
            ))}
          </Select>
        </Toolbar>
      </AppBar>

      <Box sx={{ p: 2 }}>
        <Grid container spacing={2}>
          <Grid size={{ xs: 12, md: 3 }}>
            {symbol && (
              <OrderEntry
                symbol={symbol}
                onResult={(msg, ok) => setSnack({ msg, ok })}
              />
            )}
          </Grid>
          <Grid size={{ xs: 12, md: 5 }}>
            <OrderBook book={book} />
          </Grid>
          <Grid size={{ xs: 12, md: 4 }}>
            <Trades trades={trades} />
          </Grid>
        </Grid>
      </Box>

      <Snackbar
        open={!!snack}
        autoHideDuration={4000}
        onClose={() => setSnack(null)}
        anchorOrigin={{ vertical: 'bottom', horizontal: 'center' }}
      >
        {snack ? (
          <Alert
            severity={snack.ok ? 'success' : 'error'}
            onClose={() => setSnack(null)}
          >
            {snack.msg}
          </Alert>
        ) : undefined}
      </Snackbar>
    </>
  )
}
