# mempoold

Keeps its own copy of an Ethereum node's pending transactions, grouped by
sender, and serves the per-minute sample in the `mempool.log` format.  Unlike
`geth txpool.inspect`, it is not limited by the node's pool size: transactions
the node evicts stay until they are mined, replaced, no longer covered by the
sender's balance, or not reported by the node for `-lifetime` (default 720h,
i.e. 30 days).

It follows the node over websocket or IPC, with one connection per
subscription and one for the calls, made one at a time (Besu may interleave
the frames of a reply with a notification or another reply, which breaks the
connection):

- `eth_subscribe newPendingTransactions` (with full transactions) for new txs.
  Geth takes `true`, Besu `{"includeTransactions": true}`; both are tried.
- `txpool_besuPendingTransactions` (Besu) or `txpool_inspect` (geth) at
  start and every 10 minutes, for txs that were pending before subscribing
  and to refresh the ones the node still holds.  Besu's own `txpool_inspect`
  has rounded values in another format and is not used.  If the node has
  neither, the subscription is the only source.
- `eth_subscribe newHeads` + `eth_getBlockByHash` to raise the senders' nonces
  and drop mined txs.  EIP-7702 authorities and, after a reorg or a missed block,
  all senders get their nonce requeried with `eth_getTransactionCount`.
- `eth_getBalance` every hour for the senders of txs the node hasn't reported
  for 20 minutes (e.g. after a node restart or eviction).  Like the node, it
  drops a tx whose cost (value + gas × fee cap) exceeds the sender's balance,
  and the sender's unreported txs after it, which now follow a nonce gap.
  Besu keeps such txs in its pool, so with Besu all senders' balances are
  also checked at each `txpool_besuPendingTransactions` sync.

Txs are bucketed into the 70 fee levels of the eth `ranges` in
`web/queue/mempoolv2.js` (0 to 1000 gwei), like `parse_inspect.pl` does: by the minimum fee cap
(`maxFeePerGas`, or `gasPrice` for legacy txs) along the sender's nonce chain,
starting at the sender's next nonce.  Txs after a nonce gap are kept but not
counted.  The pool is saved to `-state` every 5 minutes and on exit.

## Build and run

    go build
    ./mempoold -node ws://127.0.0.1:8546 -state /home/ethereum/mempool/mempoold.state

Geth needs `--ws --ws.api eth,txpool` (or use its IPC path for `-node`).
Besu needs `--rpc-ws-enabled --rpc-ws-api=ETH,TXPOOL`; if the large
`txpool_besuPendingTransactions` reply fails, raise `--rpc-ws-max-frame-size`.

To run it as a service, see `mempoold.service`.

## Samples

With `-samples FILE`, a sample line is appended to FILE right after the
first block of each minute, timestamped with that block's time, so all
samples show the pool at the same point of a block's slot.  The `-exec`
command runs after each sample; `push.sh` sends the lines not pushed yet
to `addlog.sh` on the web server over a persistent ssh connection
(edit `REMOTE` and `ADDLOG` in it; the node host's ssh key must be allowed
on the web server).  A failed push is retried with the next sample.

`curl http://127.0.0.1:8549/status` shows the pool size and sync state.
`/stats` returns the current pool as a sample line, or 503 until the initial
sync is done.  A row has 1 + 3*70 values: `cut -d, -f1-211`.
