package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"math/big"
	"regexp"
	"strconv"
	"sync"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/rpc"
	"golang.org/x/sync/errgroup"
)

const (
	lookupBatch  = 500              // nonce and balance queries per JSON-RPC batch
	syncInterval = 10 * time.Minute // how often to merge txpool_inspect
	blobGas      = 1 << 17          // gas per blob (EIP-4844)
)

var (
	// balanceInterval is how often the balances of the senders of txs the
	// node no longer reports are checked; unseenAfter is how long a tx
	// must be unreported to be checked (longer than syncInterval, so the
	// txs the node still has are refreshed in between).
	balanceInterval = time.Hour
	unseenAfter     = 2 * syncInterval
)

type header struct {
	Number     hexutil.Uint64 `json:"number"`
	Hash       common.Hash    `json:"hash"`
	ParentHash common.Hash    `json:"parentHash"`
	Time       hexutil.Uint64 `json:"timestamp"`
}

// rpcTx is the part of a JSON-RPC transaction object we need.
type rpcTx struct {
	From              common.Address               `json:"from"`
	Nonce             hexutil.Uint64               `json:"nonce"`
	Gas               hexutil.Uint64               `json:"gas"`
	GasPrice          *hexutil.Big                 `json:"gasPrice"`
	MaxFeePerGas      *hexutil.Big                 `json:"maxFeePerGas"`
	Value             *hexutil.Big                 `json:"value"`
	MaxFeePerBlobGas  *hexutil.Big                 `json:"maxFeePerBlobGas"`
	BlobHashes        []common.Hash                `json:"blobVersionedHashes"`
	AuthorizationList []types.SetCodeAuthorization `json:"authorizationList"`
}

func (t *rpcTx) tx(now int64) tx {
	price := t.MaxFeePerGas
	if price == nil {
		price = t.GasPrice
	}
	var gwei float64
	cost := new(big.Int)
	if price != nil {
		gwei, _ = new(big.Float).SetInt(price.ToInt()).Float64()
		gwei /= 1e9
		cost.Mul(price.ToInt(), new(big.Int).SetUint64(uint64(t.Gas)))
	}
	if t.Value != nil {
		cost.Add(cost, t.Value.ToInt())
	}
	if t.MaxFeePerBlobGas != nil {
		blobs := new(big.Int).SetUint64(uint64(len(t.BlobHashes)) * blobGas)
		cost.Add(cost, blobs.Mul(blobs, t.MaxFeePerBlobGas.ToInt()))
	}
	return tx{Gas: uint64(t.Gas), FeeCap: gwei, LastSeen: now, Cost: cost}
}

type daemon struct {
	url     string
	samples string // file to append the per-minute samples to
	hook    string // shell command to run after each sample

	mu       sync.Mutex
	pool     *pool
	head     header // latest block processed
	synced   bool   // txpool_inspect was merged since connecting
	ready    bool   // synced and all nonces looked up once: stats are valid
	noTxpool bool   // node has no txpool_inspect

	lastMinute  int64 // unix minute of the last block sampled
	hookRunning bool
	hookAgain   bool // a sample was written while the hook was running
}

// run connects to the node and follows it until an error occurs.
func (d *daemon) run(ctx context.Context) error {
	c, err := rpc.DialOptions(ctx, d.url, rpc.WithWebsocketMessageSizeLimit(1<<30))
	if err != nil {
		return err
	}
	defer c.Close()

	var head header
	if err := c.CallContext(ctx, &head, "eth_getBlockByNumber", "latest", false); err != nil {
		return err
	}
	d.mu.Lock()
	d.head = head
	d.synced = false
	// we may have missed blocks while not connected
	d.pool.forget()
	d.mu.Unlock()

	// Subscribe before fetching txpool_inspect, so no tx falls in between.
	pending := make(chan json.RawMessage, 4096)
	psub, err := c.EthSubscribe(ctx, pending, "newPendingTransactions", true)
	if err != nil {
		// Besu wants an options object instead of a bool
		psub, err = c.EthSubscribe(ctx, pending, "newPendingTransactions",
			map[string]bool{"includeTransactions": true})
	}
	if err != nil {
		return fmt.Errorf("subscribe newPendingTransactions: %w", err)
	}
	defer psub.Unsubscribe()
	heads := make(chan header, 64)
	hsub, err := c.EthSubscribe(ctx, heads, "newHeads")
	if err != nil {
		return fmt.Errorf("subscribe newHeads: %w", err)
	}
	defer hsub.Unsubscribe()

	g, ctx := errgroup.WithContext(ctx)
	g.Go(func() error { return d.receivePending(ctx, psub, pending) })
	g.Go(func() error { return d.followHeads(ctx, c, hsub, heads) })
	g.Go(func() error { return d.lookupNonces(ctx, c) })
	g.Go(func() error { return d.syncTxpool(ctx, c) })
	g.Go(func() error { return d.checkBalances(ctx, c) })
	return g.Wait()
}

func (d *daemon) receivePending(ctx context.Context, sub *rpc.ClientSubscription, ch chan json.RawMessage) error {
	for {
		select {
		case raw := <-ch:
			var t rpcTx
			if err := json.Unmarshal(raw, &t); err != nil {
				return fmt.Errorf("pending tx %.80s: %w (node sends only hashes?)", raw, err)
			}
			now := time.Now().Unix()
			d.mu.Lock()
			d.pool.add(t.From, uint64(t.Nonce), t.tx(now), true)
			d.mu.Unlock()
		case err := <-sub.Err():
			return fmt.Errorf("newPendingTransactions: %w", err)
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}

// followHeads removes the transactions included in new blocks by raising
// their senders' nonces.
func (d *daemon) followHeads(ctx context.Context, c *rpc.Client, sub *rpc.ClientSubscription, ch chan header) error {
	for {
		var h header
		select {
		case h = <-ch:
		case err := <-sub.Err():
			return fmt.Errorf("newHeads: %w", err)
		case <-ctx.Done():
			return ctx.Err()
		}
		var block struct {
			Transactions []rpcTx `json:"transactions"`
		}
		if err := c.CallContext(ctx, &block, "eth_getBlockByHash", h.Hash, true); err != nil {
			return fmt.Errorf("eth_getBlockByHash: %w", err)
		}
		// EIP-7702 authorizations also bump the authority's nonce.
		var authorities []common.Address
		for _, t := range block.Transactions {
			for _, auth := range t.AuthorizationList {
				if addr, err := auth.Authority(); err == nil {
					authorities = append(authorities, addr)
				}
			}
		}

		d.mu.Lock()
		if h.ParentHash != d.head.Hash {
			// Reorg or missed block: nonces may have changed anywhere.
			log.Printf("block %d %s does not follow %s, requerying all nonces",
				h.Number, h.Hash, d.head.Hash)
			d.pool.forget()
		}
		for _, t := range block.Transactions {
			d.pool.setNonce(t.From, uint64(t.Nonce)+1, false)
		}
		for _, addr := range authorities {
			d.pool.requestLookup(addr)
		}
		d.head = h
		// Sample the pool right after the first block of each minute, so
		// all samples are taken at the same point of a block's slot.
		var sample string
		if minute := int64(h.Time) / 60; d.samples != "" && minute > d.lastMinute {
			d.lastMinute = minute
			if d.ready {
				sample = d.sampleLocked(int64(h.Time))
			} else {
				log.Printf("block %d: not synced, skipping sample", h.Number)
			}
		}
		d.mu.Unlock()
		if sample != "" {
			d.writeSample(sample)
		}
	}
}

// lookupNonces queries the nonces of new senders, or of all senders after a
// reorg, in batches at the current head.
func (d *daemon) lookupNonces(ctx context.Context, c *rpc.Client) error {
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()
	for {
		d.mu.Lock()
		addrs := d.pool.lookupList(lookupBatch)
		head := d.head
		// If addrs is the whole backlog, looking it up gives a nonce to all
		// senders of the merged pool.  New senders keep arriving, so don't
		// wait for an empty backlog.
		initial := d.synced && !d.ready && len(addrs) < lookupBatch
		d.mu.Unlock()

		failed := 0
		exact := true
		if len(addrs) > 0 {
			nonces := make([]hexutil.Uint64, len(addrs))
			batch := make([]rpc.BatchElem, len(addrs))
			at := map[string]any{"blockHash": head.Hash}
			for i, addr := range addrs {
				batch[i] = rpc.BatchElem{
					Method: "eth_getTransactionCount",
					Args:   []any{addr, at},
					Result: &nonces[i],
				}
			}
			if err := c.BatchCallContext(ctx, batch); err != nil {
				return fmt.Errorf("eth_getTransactionCount: %w", err)
			}
			d.mu.Lock()
			exact = d.head.Hash == head.Hash
			for i, addr := range addrs {
				if batch[i].Error != nil {
					failed++
					continue
				}
				d.pool.lookedUp(addr, uint64(nonces[i]), exact)
			}
			d.mu.Unlock()
			if failed > 0 {
				log.Printf("eth_getTransactionCount failed for %d addresses at %s: %v",
					failed, head.Hash, batch[0].Error)
			}
		}
		if initial && exact && failed == 0 {
			d.mu.Lock()
			log.Printf("synced: %d txs from %d senders", d.pool.numTxs, len(d.pool.accounts))
			d.ready = true
			d.mu.Unlock()
		}
		// Continue right away while there is a backlog.
		if len(addrs) < lookupBatch || failed > 0 {
			select {
			case <-ticker.C:
			case <-ctx.Done():
				return ctx.Err()
			}
		}
	}
}

// inspectRe matches the value, gas and gas price at the end of a
// txpool_inspect entry: "<to>: <value> wei + <gas> gas × <gasprice> wei".
var inspectRe = regexp.MustCompile(`(\d+) wei \+ (\d+) gas \S+ (\d+) wei$`)

// syncTxpool periodically merges the node's whole pool: initially to learn
// the txs that were pending before we subscribed, later to refresh LastSeen
// of the txs the node still has and to catch anything we missed.
// txpool_inspect has all we need: for EIP-1559 txs its gas price is the fee
// cap.  It is much smaller than txpool_content, which over a slow link can
// exceed geth's 10s write timeout and then arrives truncated.
func (d *daemon) syncTxpool(ctx context.Context, c *rpc.Client) error {
	for {
		var content struct {
			Pending map[common.Address]map[string]string `json:"pending"`
			Queued  map[common.Address]map[string]string `json:"queued"`
		}
		err := c.CallContext(ctx, &content, "txpool_inspect")
		var rpcErr rpc.Error
		if errors.As(err, &rpcErr) {
			// e.g. Besu: rely on the subscription alone
			d.mu.Lock()
			if !d.noTxpool {
				log.Printf("txpool_inspect not available: %v", err)
				d.noTxpool = true
			}
			d.synced = true
			d.mu.Unlock()
			return nil
		} else if err != nil {
			return fmt.Errorf("txpool_inspect: %w", err)
		}
		now := time.Now().Unix()
		d.mu.Lock()
		for _, txs := range []map[common.Address]map[string]string{content.Pending, content.Queued} {
			for from, byNonce := range txs {
				for nonce, entry := range byNonce {
					n, err := strconv.ParseUint(nonce, 10, 64)
					m := inspectRe.FindStringSubmatch(entry)
					if err != nil || m == nil {
						continue
					}
					value, _ := new(big.Int).SetString(m[1], 10)
					gas, _ := strconv.ParseUint(m[2], 10, 64)
					price, _ := new(big.Int).SetString(m[3], 10)
					gwei, _ := new(big.Float).SetInt(price).Float64()
					// The blob fee of blob txs is missing, which only
					// underestimates the cost.
					cost := price.Mul(price, new(big.Int).SetUint64(gas))
					cost.Add(cost, value)
					// the subscription may already have delivered a replacement
					d.pool.add(from, n, tx{Gas: gas, FeeCap: gwei / 1e9, LastSeen: now, Cost: cost}, false)
				}
			}
		}
		d.synced = true
		d.mu.Unlock()

		select {
		case <-time.After(syncInterval):
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}

// checkBalances periodically drops the txs the node no longer reports
// whose sender can't pay for them any more.  The node drops such txs
// itself, but we keep the txs the node forgets, e.g. when it restarts or
// evicts them, so we must check them ourselves.
func (d *daemon) checkBalances(ctx context.Context, c *rpc.Client) error {
	ticker := time.NewTicker(balanceInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ticker.C:
		case <-ctx.Done():
			return ctx.Err()
		}
		cutoff := time.Now().Add(-unseenAfter).Unix()
		d.mu.Lock()
		addrs := d.pool.unseenSenders(cutoff)
		ready := d.ready
		d.mu.Unlock()
		if !ready {
			continue
		}
		checked, dropped, retries := 0, 0, 0
		for len(addrs) > 0 {
			chunk := addrs[:min(len(addrs), lookupBatch)]
			d.mu.Lock()
			head := d.head
			d.mu.Unlock()
			balances := make([]hexutil.Big, len(chunk))
			batch := make([]rpc.BatchElem, len(chunk))
			at := map[string]any{"blockHash": head.Hash}
			for i, addr := range chunk {
				batch[i] = rpc.BatchElem{
					Method: "eth_getBalance",
					Args:   []any{addr, at},
					Result: &balances[i],
				}
			}
			if err := c.BatchCallContext(ctx, batch); err != nil {
				return fmt.Errorf("eth_getBalance: %w", err)
			}
			d.mu.Lock()
			// A new block may have raised a balance: query the chunk
			// again, or leave it to the next round.
			same := d.head.Hash == head.Hash
			if same {
				for i, addr := range chunk {
					if batch[i].Error == nil {
						checked++
						dropped += d.pool.checkBalance(addr, balances[i].ToInt(), cutoff)
					}
				}
			}
			d.mu.Unlock()
			if same || retries == 3 {
				addrs = addrs[len(chunk):]
				retries = 0
			} else {
				retries++
			}
		}
		log.Printf("balance check: %d senders, dropped %d txs", checked, dropped)
	}
}
