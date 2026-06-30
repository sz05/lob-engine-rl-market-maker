import {
  Card,
  CardContent,
  Typography,
  List,
  ListItem,
  Box,
} from '@mui/material'
import type { Trade } from './api'

interface Props {
  trades: Trade[]
}

export default function Trades({ trades }: Props) {
  return (
    <Card>
      <CardContent>
        <Typography variant="h6" gutterBottom>
          Recent Trades
        </Typography>
        <List
          dense
          sx={{ maxHeight: 480, overflowY: 'auto', pt: 0 }}
        >
          {trades.length === 0 && (
            <ListItem>
              <Typography variant="body2" color="text.secondary">
                No trades yet
              </Typography>
            </ListItem>
          )}
          {trades.map((t, i) => (
            <ListItem
              key={i}
              sx={{
                display: 'flex',
                justifyContent: 'space-between',
                color: t.takerSide === 'buy' ? '#2e7d32' : '#d32f2f',
                py: 0.25,
              }}
            >
              <Box component="span">{t.price.toFixed(2)}</Box>
              <Box component="span">× {t.quantity}</Box>
            </ListItem>
          ))}
        </List>
      </CardContent>
    </Card>
  )
}
