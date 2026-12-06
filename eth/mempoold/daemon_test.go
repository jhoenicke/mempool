package main

import (
	"context"
	"encoding/json"
	"fmt"
	"math/big"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/rpc"
)

var (
	alice = common.HexToAddress("0xa1")
	bob   = common.HexToAddress("0xb0")
)

func jsonTx(from common.Address, nonce uint64, gwei uint64) map[string]any {
	return map[string]any{
		"from":         from,
		"nonce":        fmt.Sprintf("0x%x", nonce),
		"gas":          "0x5208",
		"maxFeePerGas": fmt.Sprintf("0x%x", gwei*1e9),
	}
}

func blockHash(n uint64) common.Hash {
	return common.BigToHash(new(big.Int).SetUint64(n))
}

func jsonHead(n uint64) map[string]any {
	return map[string]any{
		"number":     fmt.Sprintf("0x%x", n),
		"hash":       blockHash(n),
		"parentHash": blockHash(n - 1),
		"timestamp":  fmt.Sprintf("0x%x", n*12),
	}
}

// fakeNode serves the few JSON-RPC calls the daemon uses.
type fakeNode struct {
	mu       sync.Mutex
	nonces   map[common.Address]uint64
	balances map[common.Address]*big.Int
	txpool   map[string]any
	blocks   map[common.Hash][]any
	head     uint64
	besu     bool  // reject geth's newPendingTransactions parameter
	besuPool []any // served by txpool_besuPendingTransactions
	notifier [2]*rpc.Notifier
	subs     [2]*rpc.Subscription // pending, heads
}

func (f *fakeNode) subscribe(ctx context.Context, i int) (*rpc.Subscription, error) {
	n, _ := rpc.NotifierFromContext(ctx)
	f.mu.Lock()
	defer f.mu.Unlock()
	f.notifier[i], f.subs[i] = n, n.CreateSubscription()
	return f.subs[i], nil
}

func (f *fakeNode) NewPendingTransactions(ctx context.Context, opts json.RawMessage) (*rpc.Subscription, error) {
	var full bool
	if json.Unmarshal(opts, &full) == nil && f.besu {
		return nil, fmt.Errorf("invalid params")
	}
	return f.subscribe(ctx, 0)
}

func (f *fakeNode) NewHeads(ctx context.Context) (*rpc.Subscription, error) {
	return f.subscribe(ctx, 1)
}

func (f *fakeNode) notify(i int, v any) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.notifier[i].Notify(f.subs[i].ID, v)
}

func (f *fakeNode) GetBlockByNumber(tag string, full bool) map[string]any {
	f.mu.Lock()
	defer f.mu.Unlock()
	return jsonHead(f.head)
}

func (f *fakeNode) GetBlockByHash(hash common.Hash, full bool) map[string]any {
	f.mu.Lock()
	defer f.mu.Unlock()
	return map[string]any{"transactions": f.blocks[hash]}
}

func (f *fakeNode) GetTransactionCount(addr common.Address, at json.RawMessage) string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return fmt.Sprintf("0x%x", f.nonces[addr])
}

func (f *fakeNode) GetBalance(addr common.Address, at json.RawMessage) *hexutil.Big {
	f.mu.Lock()
	defer f.mu.Unlock()
	if b := f.balances[addr]; b != nil {
		return (*hexutil.Big)(b)
	}
	return new(hexutil.Big)
}

type fakeTxpool struct{ f *fakeNode }

func (t fakeTxpool) Inspect() map[string]any {
	t.f.mu.Lock()
	defer t.f.mu.Unlock()
	return t.f.txpool
}

type fakeBesuTxpool struct{ f *fakeNode }

func (t fakeBesuTxpool) Inspect() map[string]any { return fakeTxpool(t).Inspect() }

func (t fakeBesuTxpool) BesuPendingTransactions(numResults int) []any {
	t.f.mu.Lock()
	defer t.f.mu.Unlock()
	return t.f.besuPool[:min(numResults, len(t.f.besuPool))]
}

func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	for i := 0; i < 500; i++ {
		if cond() {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("timeout waiting for %s", what)
}

// levels returns the counts per fee level as "gwei:count" pairs.
func levels(d *daemon) string {
	d.mu.Lock()
	defer d.mu.Unlock()
	count, _, _ := d.pool.stats()
	var s []string
	for i, c := range count {
		if c != 0 {
			s = append(s, fmt.Sprintf("%g:%d", feeLimits[i], c))
		}
	}
	return strings.Join(s, " ")
}

func TestDaemon(t *testing.T) {
	f := &fakeNode{
		nonces: map[common.Address]uint64{alice: 5},
		head:   100,
		blocks: map[common.Hash][]any{},
		txpool: map[string]any{
			"pending": map[string]any{
				alice.Hex(): map[string]any{
					"5": "0x00000000000000000000000000000000000000b0: 0 wei + 21000 gas × 10000000000 wei",
					"6": "contract creation: 1 wei + 21000 gas × 20000000000 wei",
				},
			},
			"queued": map[string]any{},
		},
	}
	srv := rpc.NewServer()
	srv.RegisterName("eth", f)
	srv.RegisterName("txpool", fakeTxpool{f})
	hs := httptest.NewServer(srv.WebsocketHandler([]string{"*"}))
	defer hs.Close()

	dir := t.TempDir()
	d := &daemon{
		url:     "ws://" + hs.Listener.Addr().String(),
		pool:    newPool(),
		samples: dir + "/samples.log",
		hook:    "echo ran >> " + dir + "/hook",
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go d.run(ctx)

	waitFor(t, "sync", func() bool { d.mu.Lock(); defer d.mu.Unlock(); return d.ready })
	if got, want := levels(d), "10:2"; got != want {
		t.Fatalf("after sync: %s, want %s", got, want)
	}

	// bob is new (nonce 0), alice replaces nonce 6 and adds one with a gap
	f.notify(0, jsonTx(bob, 0, 3))
	f.notify(0, jsonTx(alice, 6, 30))
	f.notify(0, jsonTx(alice, 8, 50))
	waitFor(t, "pending txs", func() bool { return levels(d) == "3:1 10:2" })

	// alice's nonce 5 gets mined
	f.mu.Lock()
	f.head++
	f.nonces[alice] = 6
	f.blocks[blockHash(f.head)] = []any{jsonTx(alice, 5, 10)}
	f.mu.Unlock()
	f.notify(1, jsonHead(101))
	waitFor(t, "block", func() bool { return levels(d) == "3:1 30:1" })

	// gap filled
	f.notify(0, jsonTx(alice, 7, 40))
	waitFor(t, "gap", func() bool { return levels(d) == "3:1 30:3" })

	d.mu.Lock()
	n := d.pool.numTxs
	d.mu.Unlock()
	if n != 4 {
		t.Fatalf("numTxs = %d, want 4", n)
	}

	// Block 101 (time 1212) was the first one in its minute and sampled
	// after alice's nonce 5 was mined.  Blocks 102-104 are in the same
	// minute, block 105 (time 1260) starts the next one.
	for n := uint64(102); n <= 105; n++ {
		f.notify(1, jsonHead(n))
	}
	waitFor(t, "hook", func() bool {
		hook, _ := os.ReadFile(dir + "/hook")
		d.mu.Lock()
		defer d.mu.Unlock()
		return d.head.Number == 105 && !d.hookRunning && len(hook) > 0
	})
	data, err := os.ReadFile(d.samples)
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSuffix(string(data), "\n"), "\n")
	if len(lines) != 2 || !strings.HasPrefix(lines[0], "[1212,[") || !strings.HasPrefix(lines[1], "[1260,[") {
		t.Fatalf("samples:\n%s", data)
	}
	var row []any
	if err := json.Unmarshal([]byte(strings.TrimSuffix(lines[0], ",")), &row); err != nil {
		t.Fatal(err)
	}
	if got := fmt.Sprint(row[1].([]any)[39]); got != "1" { // bob at 3 gwei
		t.Fatalf("count at 3 gwei = %s in %s", got, lines[0])
	}
	if lastSampleMinute(d.samples) != 21 {
		t.Fatalf("lastSampleMinute = %d", lastSampleMinute(d.samples))
	}
}

func TestEvictAndPersist(t *testing.T) {
	p := newPool()
	p.add(alice, 0, tx{Gas: 1, FeeCap: 5}, true)
	p.add(alice, 1, tx{Gas: 1, FeeCap: 50, Cost: big.NewInt(1e18)}, true)
	p.add(bob, 0, tx{Gas: 1, FeeCap: 2, LastSeen: 100}, true)
	p.add(bob, 1, tx{Gas: 1, FeeCap: 1}, true)
	p.lookedUp(alice, 0, true)
	p.lookedUp(bob, 0, true)
	p.evict(3) // keeps 2: alice's chain, bob's go first (lower fees)
	if p.numTxs != 2 || p.accounts[bob] != nil {
		t.Fatalf("evict left %d txs, bob %v", p.numTxs, p.accounts[bob])
	}

	path := t.TempDir() + "/state"
	d := &daemon{pool: p}
	if err := d.save(path); err != nil {
		t.Fatal(err)
	}
	q := newPool()
	if err := load(q, path); err != nil {
		t.Fatal(err)
	}
	if q.numTxs != 2 || q.accounts[alice].Txs[1].FeeCap != 50 ||
		q.accounts[alice].Txs[1].Cost.Cmp(big.NewInt(1e18)) != 0 || q.accounts[alice].Txs[0].Cost != nil {
		t.Fatalf("loaded %+v", q.accounts[alice])
	}
	q.expire(1)
	if q.numTxs != 0 || len(q.accounts) != 0 {
		t.Fatalf("expire left %d txs", q.numTxs)
	}
}

func TestCheckBalance(t *testing.T) {
	p := newPool()
	cost := func(c int64) *big.Int { return big.NewInt(c) }
	p.add(alice, 0, tx{Gas: 1, FeeCap: 1, LastSeen: 10, Cost: cost(50)}, true)
	p.add(alice, 1, tx{Gas: 1, FeeCap: 1, LastSeen: 10, Cost: cost(150)}, true)
	p.add(alice, 2, tx{Gas: 1, FeeCap: 1, LastSeen: 100, Cost: cost(10)}, true) // still reported
	p.add(alice, 3, tx{Gas: 1, FeeCap: 1, LastSeen: 10, Cost: cost(10)}, true)
	p.add(bob, 0, tx{Gas: 1, FeeCap: 1, LastSeen: 100, Cost: cost(500)}, true)
	p.add(bob, 1, tx{Gas: 1, FeeCap: 1, LastSeen: 10}, true) // cost unknown
	if got := len(p.unseenSenders(50)); got != 1 {
		t.Fatalf("unseenSenders = %d, want 1 (alice)", got)
	}
	// alice can pay nonce 0, but not 1; 3 follows the gap; 2 is reported
	if n := p.checkBalance(alice, big.NewInt(100), 50); n != 2 {
		t.Fatalf("dropped %d, want 2", n)
	}
	acc := p.accounts[alice]
	if _, ok := acc.Txs[0]; !ok || len(acc.Txs) != 2 || p.numTxs != 4 {
		t.Fatalf("left %v, numTxs %d", acc.Txs, p.numTxs)
	}
	// reported or unknown cost: kept
	if n := p.checkBalance(bob, big.NewInt(0), 50); n != 0 {
		t.Fatalf("dropped %d of bob's txs", n)
	}
}

func TestDaemonBalanceCheck(t *testing.T) {
	defer func(i, u time.Duration) { balanceInterval, unseenAfter = i, u }(balanceInterval, unseenAfter)
	balanceInterval = 50 * time.Millisecond
	unseenAfter = -time.Hour // every tx counts as unreported

	f := &fakeNode{
		nonces: map[common.Address]uint64{alice: 5},
		// pays nonce 5 (21000 gas * 10 gwei), but not nonce 6 (20 gwei + 1 wei)
		balances: map[common.Address]*big.Int{alice: big.NewInt(300000e9)},
		head:     100,
		blocks:   map[common.Hash][]any{},
		txpool: map[string]any{
			"pending": map[string]any{
				alice.Hex(): map[string]any{
					"5": "0x00000000000000000000000000000000000000b0: 0 wei + 21000 gas × 10000000000 wei",
					"6": "contract creation: 1 wei + 21000 gas × 20000000000 wei",
				},
			},
			"queued": map[string]any{},
		},
	}
	srv := rpc.NewServer()
	srv.RegisterName("eth", f)
	srv.RegisterName("txpool", fakeTxpool{f})
	hs := httptest.NewServer(srv.WebsocketHandler([]string{"*"}))
	defer hs.Close()

	d := &daemon{url: "ws://" + hs.Listener.Addr().String(), pool: newPool()}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	go d.run(ctx)
	waitFor(t, "sync", func() bool { d.mu.Lock(); defer d.mu.Unlock(); return d.ready })
	waitFor(t, "balance check", func() bool { return levels(d) == "10:1" })

	// bob's tx costs 21000 gas * 3 gwei + 1 ether
	bobTx := jsonTx(bob, 0, 3)
	bobTx["value"] = "0xde0b6b3a7640000"
	f.mu.Lock()
	f.balances[bob] = big.NewInt(21000*3e9 + 1e18)
	f.mu.Unlock()
	f.notify(0, bobTx)
	waitFor(t, "bob's tx", func() bool { return levels(d) == "3:1 10:1" })
	time.Sleep(3 * balanceInterval)
	if got := levels(d); got != "3:1 10:1" {
		t.Fatalf("bob can pay, but got %s", got)
	}
	// bob spends one wei too much elsewhere
	f.mu.Lock()
	f.balances[bob] = big.NewInt(21000*3e9 + 1e18 - 1)
	f.mu.Unlock()
	waitFor(t, "bob's tx dropped", func() bool { return levels(d) == "10:1" })
}

// besuInspect is a txpool_inspect reply as Besu sends it.
var besuInspect = map[string]any{
	"pending": map[string]any{
		alice.Hex(): map[string]any{
			"5": "{sequence: 1, addedAt: 1796576058253, isLocal=false, hasPriority=false, score=127, 0x4d59={MessageCall, 5, " + alice.Hex() + ", EIP1559, mf: 10.00 gwei, pf: 1.00 gwei, gl: 21000, v: 0 wei, to: 0xd5a6b33dd985e4f874166e5a41f1a8f75d05f81b}}",
		},
	},
}

func TestDaemonBesu(t *testing.T) {
	for _, tc := range []struct {
		txpool any // txpool API: nil, fakeTxpool or fakeBesuTxpool
		method string
		want   string
	}{
		{"besu", txpoolBesu, "10:1"}, // alice can't pay for nonce 6
		{"inspect", "none", ""},      // Besu's txpool_inspect alone is useless
		{nil, "none", ""},
	} {
		f := &fakeNode{
			nonces:   map[common.Address]uint64{alice: 5},
			head:     100,
			blocks:   map[common.Hash][]any{},
			besu:     true,
			besuPool: []any{jsonTx(alice, 5, 10), jsonTx(alice, 6, 20), jsonTx(alice, 7, 10)},
			txpool:   besuInspect,
			// pays nonce 5 and 7 (21000 gas * 10 gwei), but not 6 (20 gwei)
			balances: map[common.Address]*big.Int{alice: big.NewInt(300000e9)},
		}
		srv := rpc.NewServer()
		srv.RegisterName("eth", f)
		switch tc.txpool {
		case "besu":
			srv.RegisterName("txpool", fakeBesuTxpool{f})
		case "inspect":
			srv.RegisterName("txpool", fakeTxpool{f})
		}
		hs := httptest.NewServer(srv.WebsocketHandler([]string{"*"}))
		defer hs.Close()

		d := &daemon{url: "ws://" + hs.Listener.Addr().String(), pool: newPool()}
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		go d.run(ctx)

		waitFor(t, "sync", func() bool { d.mu.Lock(); defer d.mu.Unlock(); return d.ready })
		d.mu.Lock()
		got := d.txpool
		d.mu.Unlock()
		if got != tc.method {
			t.Fatalf("txpool = %q, want %q", got, tc.method)
		}
		if got := levels(d); got != tc.want {
			t.Fatalf("after sync (txpool %s): %q, want %q", tc.method, got, tc.want)
		}
		// the subscription works with Besu's parameter
		f.notify(0, jsonTx(bob, 0, 3))
		waitFor(t, "pending tx", func() bool { return strings.HasPrefix(levels(d), "3:1") })
	}
}
