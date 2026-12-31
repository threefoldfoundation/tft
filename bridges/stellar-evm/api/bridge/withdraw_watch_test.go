package bridge

// Tests of SubscribeWithdraw and validateWithdrawal against the scriptable fakeeth node, in process.

import (
	"context"
	"crypto/ecdsa"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/ethclient"
	"github.com/stellar/go/clients/horizonclient"
	"github.com/stellar/go/keypair"
	"github.com/stellar/go/txnbuild"

	tfeth "github.com/threefoldfoundation/tft/bridges/stellar-evm/eth"
	"github.com/threefoldfoundation/tft/bridges/stellar-evm/internal/fakeeth"
	"github.com/threefoldfoundation/tft/bridges/stellar-evm/multisig"
	"github.com/threefoldfoundation/tft/bridges/stellar-evm/state"
	"github.com/threefoldfoundation/tft/bridges/stellar-evm/stellar"
)

const (
	testHead = 20_000_000
	// any valid Stellar address works as the destination of a fake withdraw
	testDest = "GA47YZA3PKFUZMPLQ3B5F2E3CJIB57TGGU7SPCQT2WAEYKN766PWIMB3"
)

var testReceiver = common.HexToHash("0x1111")

type rig struct {
	t      *testing.T
	n      *fakeeth.Node
	chain  *fakeeth.Chain // only in a rig for mints
	bc     *BridgeContract
	wc     chan WithdrawEvent
	gate   sync.Mutex // held while the consumer is stalled
	mu     sync.Mutex
	got    map[common.Hash]int
	ended  chan error
	cancel context.CancelFunc
	ctx    context.Context
}

// newRig starts a fake node at testHead and a BridgeContract connected to it, with the head loop running
func newRig(t *testing.T) *rig {
	key, _ := crypto.GenerateKey()
	cfg, _ := tfeth.GetEthNetworkConfiguration("hardhat")
	return startRig(t, key, cfg, nil)
}

// startRig is newRig with a given eth account, network and chain
func startRig(t *testing.T, key *ecdsa.PrivateKey, cfg tfeth.NetworkConfiguration, chain *fakeeth.Chain) *rig {
	n := fakeeth.New(testHead)
	n.Chain = chain
	url, stop, err := n.Serve("127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	cl, err := ethclient.Dial(url)
	if err != nil {
		t.Fatal(err)
	}
	tft, err := createTft20Contract(cfg, cl)
	if err != nil {
		t.Fatal(err)
	}
	r := &rig{t: t, n: n, chain: chain, wc: make(chan WithdrawEvent), got: map[common.Hash]int{}, ended: make(chan error, 1)}
	r.bc = &BridgeContract{networkName: "hardhat", networkConfig: cfg, tftContract: tft,
		ethc: &EthClient{Client: cl, privateKey: key, address: crypto.PubkeyToAddress(key.PublicKey)}}
	ctx, cancel := context.WithCancel(context.Background())
	r.cancel = cancel
	heads := make(chan *types.Header)
	go r.bc.Loop(heads)
	go func() {
		for {
			select {
			case <-heads:
			case <-ctx.Done():
				return
			}
		}
	}()
	// the consumer stands in for the bridge loop: it takes the events unless stalled, like the bridge
	// loop while it is paying out
	go func() {
		for ctx.Err() == nil {
			r.gate.Lock()
			select {
			case ev := <-r.wc:
				r.mu.Lock()
				r.got[ev.txHash]++
				r.mu.Unlock()
			default:
			}
			r.gate.Unlock()
			time.Sleep(200 * time.Microsecond)
		}
	}()
	t.Cleanup(func() {
		cancel()
		cl.Close()
		stop()
	})
	r.ctx = ctx
	return r
}

func (r *rig) subscribe(start uint64) {
	go func() { r.ended <- r.bc.SubscribeWithdraw(r.ctx, r.wc, start) }()
}

func (r *rig) count(h common.Hash) int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.got[h]
}

// wait polls cond for at most d and fails the test with what when it stays false
func (r *rig) wait(d time.Duration, what string, cond func() bool) {
	r.t.Helper()
	for end := time.Now().Add(d); time.Now().Before(end); time.Sleep(10 * time.Millisecond) {
		if cond() {
			return
		}
	}
	r.t.Fatalf("timeout after %s waiting for: %s", d, what)
}

func (r *rig) waitDelivered(d time.Duration, what string, hashes ...common.Hash) {
	r.t.Helper()
	r.wait(d, what, func() bool {
		for _, h := range hashes {
			if r.count(h) == 0 {
				return false
			}
		}
		return true
	})
}

func (r *rig) waitLive(d time.Duration) {
	r.t.Helper()
	r.wait(d, "withdraws live", r.bc.WithdrawsLive)
}

func (r *rig) logCalls() []fakeeth.Range {
	var c []fakeeth.Range
	r.n.Set(func(n *fakeeth.Node) { c = append(c, n.LogCalls...) })
	return c
}

func (r *rig) put(ago uint64) common.Hash {
	h, _, err := r.n.Withdraw(testDest, 100000000, 1, ago, testReceiver)
	if err != nil {
		r.t.Fatal(err)
	}
	return h[0]
}

// a withdraw mined at any moment around subscribing and scanning must not fall in between.
// The node mines a block with a withdraw during each of the first rpc calls of SubscribeWithdraw.
func TestNoGapBetweenSubscribeAndScan(t *testing.T) {
	r := newRig(t)
	var mined []common.Hash
	var mu sync.Mutex
	r.n.Set(func(n *fakeeth.Node) {
		n.Hook = func(ev string) {
			mu.Lock()
			defer mu.Unlock()
			if len(mined) < 4 {
				mined = append(mined, r.n.Mine(testDest, 100000000, 1, false)...)
			}
		}
	})
	r.subscribe(testHead - 10)
	r.waitLive(5 * time.Second)
	mu.Lock()
	defer mu.Unlock()
	if len(mined) != 4 {
		t.Fatalf("%d blocks mined during subscribe and scan, want 4", len(mined))
	}
	r.waitDelivered(3*time.Second, "the 4 withdraws mined during blockNumber, subscribe, blockNumber and getLogs", mined...)
}

// the catch-up scan is chunked to the node's range limit, covers every block once and in order
func TestCatchUpIsChunkedAndComplete(t *testing.T) {
	r := newRig(t)
	r.n.Set(func(n *fakeeth.Node) { n.MaxRange = 5000 })
	const back = 23_456
	start := uint64(testHead - back)
	hashes := []common.Hash{r.put(back), r.put(back - 4999), r.put(back - 5000), r.put(back - 9999), r.put(12_345), r.put(1), r.put(0)}
	r.subscribe(start)
	r.waitLive(5 * time.Second)
	r.waitDelivered(time.Second, "all withdraws of the catch-up range", hashes...)
	for _, h := range hashes {
		if c := r.count(h); c != 1 {
			t.Errorf("withdraw %s delivered %dx, want 1", h, c)
		}
	}
	next := start
	for _, c := range r.logCalls() {
		if c.From != next || c.To < c.From || c.To-c.From+1 > 5000 {
			t.Fatalf("eth_getLogs ranges not contiguous chunks of at most 5000: %v", r.logCalls())
		}
		next = c.To + 1
	}
	if next != testHead+1 {
		t.Fatalf("scan ended at %d, want %d: %v", next-1, testHead, r.logCalls())
	}
}

// a failing chunk is retried from its own start: nothing after it is skipped and the chunks before
// it are not sent again on every retry
func TestFailedChunkIsRetriedNotSkippedNotResent(t *testing.T) {
	r := newRig(t)
	start := uint64(testHead - 12_000)
	fails := 2
	r.n.Set(func(n *fakeeth.Node) {
		n.FailLogsFn = func(from, to uint64) error {
			if from == start+5000 && fails > 0 {
				fails--
				return errors.New("temporary failure")
			}
			return nil
		}
	})
	a, b, c := r.put(11_000), r.put(6_000), r.put(500)
	r.subscribe(start)
	r.waitDelivered(15*time.Second, "withdraws in and after the failed chunk", a, b, c)
	r.waitLive(time.Second)
	if n := r.count(a); n != 1 {
		t.Errorf("withdraw before the failed chunk delivered %dx, want 1", n)
	}
	first := 0
	for _, lc := range r.logCalls() {
		if lc.From == start {
			first++
		}
	}
	if first != 1 {
		t.Errorf("first chunk queried %dx, want 1: %v", first, r.logCalls())
	}
}

// after a long time live, a reconnect scans from the last head minus the overlap, not from the
// height the bridge started at, and still finds a withdraw made during the outage
func TestScanStartFollowsHeadWhileLive(t *testing.T) {
	r := newRig(t)
	r.subscribe(testHead)
	r.waitLive(5 * time.Second)
	r.n.Advance(50_000, true)
	r.wait(3*time.Second, "head loop saw the new head", func() bool { return r.bc.lastHead.Load() == testHead+50_000 })
	live := r.n.Mine(testDest, 100000000, 1, false)
	r.waitDelivered(3*time.Second, "live withdraw", live...)
	r.wait(3*time.Second, "head loop saw the mined head", func() bool { return r.bc.lastHead.Load() == testHead+50_001 })

	r.n.Set(func(n *fakeeth.Node) { n.LogCalls = nil })
	r.n.Outage(true)
	r.wait(3*time.Second, "bridge noticed the outage", func() bool { return !r.bc.WithdrawsLive() })
	r.n.Advance(10, false)
	missed := r.put(5)
	r.n.Outage(false)
	r.waitDelivered(15*time.Second, "withdraw made during the outage", missed)
	r.waitLive(3 * time.Second)
	calls := r.logCalls()
	want := uint64(testHead + 50_001 - withdrawScanOverlap)
	if len(calls) != 1 || calls[0].From != want {
		t.Fatalf("reconnect scan %v, want one call from %d", calls, want)
	}
}

// while reconnects keep failing, the scan start must stay where the last live subscription ended,
// also when heads arrive again and move on
func TestScanStartStaysWhileReconnectFails(t *testing.T) {
	r := newRig(t)
	r.subscribe(testHead)
	r.waitLive(5 * time.Second)
	r.n.Tick()
	r.wait(3*time.Second, "head loop saw a head", func() bool { return r.bc.lastHead.Load() == testHead+1 })

	r.n.Outage(true)
	r.wait(3*time.Second, "bridge noticed the outage", func() bool { return !r.bc.WithdrawsLive() })
	r.n.Advance(5, false)
	missed := r.put(0)
	r.n.Advance(6000, false)
	r.n.Set(func(n *fakeeth.Node) { n.FailLogs = 2 })
	r.n.Outage(false)
	stop := make(chan struct{})
	defer close(stop)
	go func() {
		for {
			select {
			case <-stop:
				return
			case <-time.After(100 * time.Millisecond):
				r.n.Tick()
			}
		}
	}()
	r.waitDelivered(25*time.Second, "withdraw made during the outage, after 2 failed catch-up scans", missed)
	var failed int
	r.n.Set(func(n *fakeeth.Node) { failed = n.Stats["getLogsFailed"] })
	if failed != 2 {
		t.Fatalf("%d failed scans, want 2", failed)
	}
}

// the connection is cut while a long catch-up scan is blocked on the bridge loop, a withdraw is mined
// while no subscription exists and more than the overlap of blocks passes before the scan ends
func TestSubscriptionDiesDuringScan(t *testing.T) {
	r := newRig(t)
	start := uint64(testHead - 12_000)
	old := r.put(11_000)
	r.gate.Lock()
	r.subscribe(start)
	r.wait(5*time.Second, "scan started with the subscription open", func() bool { return len(r.logCalls()) >= 1 && r.n.LogSubs() == 1 })
	if r.bc.WithdrawsLive() {
		t.Fatal("withdraws reported live during the catch-up scan")
	}
	r.n.DropConns()
	r.wait(5*time.Second, "log subscription gone on the node", func() bool { return r.n.LogSubs() == 0 })
	missed := r.n.Mine(testDest, 100000000, 1, false)
	r.n.Advance(3000, false)
	r.wait(10*time.Second, "head loop reconnected and saw the new head", func() bool {
		r.n.Tick()
		return r.bc.lastHead.Load() > testHead+3000
	})
	if r.bc.WithdrawsLive() {
		t.Fatal("withdraws reported live during the catch-up scan")
	}
	r.gate.Unlock()
	r.waitDelivered(5*time.Second, "withdraw found by the scan", old)
	r.waitDelivered(20*time.Second, "withdraw mined after the subscription died during the scan", missed...)
	r.waitLive(3 * time.Second)
}

// a node behind the scan start must not be taken live: the blocks it jumps over while it syncs are
// never delivered on the subscription
func TestNodeBehindWaitsThenScans(t *testing.T) {
	r := newRig(t)
	start := uint64(testHead + 5000)
	r.subscribe(start)
	time.Sleep(1500 * time.Millisecond)
	if r.bc.WithdrawsLive() {
		t.Fatal("withdraws live on a node 5000 blocks behind the scan start")
	}
	r.n.Advance(5100, false)
	h := r.put(90)
	r.waitDelivered(15*time.Second, "withdraw in a block the node jumped over while it synced", h)
	r.waitLive(3 * time.Second)
	select {
	case err := <-r.ended:
		t.Fatalf("SubscribeWithdraw ended: %v", err)
	default:
	}
}

// reorg right after subscribing, on a node that drops live logs below the fromBlock of the
// subscription like geth: a withdraw in a new block below the subscribe head must arrive, and the
// removed log of the old block must not be handled as a new withdraw
func TestReorgBelowSubscribeHead(t *testing.T) {
	r := newRig(t)
	r.n.Set(func(n *fakeeth.Node) { n.HonorFromBlock = true })
	r.subscribe(testHead)
	r.waitLive(5 * time.Second)
	first := r.n.Mine(testDest, 100000000, 1, false)
	r.waitDelivered(3*time.Second, "live withdraw", first...)
	removed, added := r.n.Reorg(3, testDest, 200000000, 2)
	if len(removed) != 1 || removed[0] != first[0] {
		t.Fatalf("reorg removed %v, want %v", removed, first)
	}
	r.waitDelivered(3*time.Second, "withdraw in a reorged block below the subscribe head", added...)
	time.Sleep(200 * time.Millisecond)
	if c := r.count(first[0]); c != 1 {
		t.Fatalf("removed withdraw delivered %dx, want 1 (the removed log is not a new event)", c)
	}
}

// fakeHorizon serves a vault history with one payout, for the withdraw with hash paid. Everything else
// fails, so nothing can be paid out.
func fakeHorizon(t *testing.T, vault string, paid common.Hash) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if req.URL.Path != "/accounts/"+vault+"/transactions" {
			http.Error(w, "{}", http.StatusInternalServerError)
			return
		}
		records := []map[string]interface{}{}
		if req.URL.Query().Get("cursor") == "" {
			records = append(records, map[string]interface{}{
				"hash": "01", "paging_token": "1", "successful": true, "source_account": vault,
				"memo_type": "hash", "memo": base64.StdEncoding.EncodeToString(paid.Bytes()),
			})
		}
		w.Header().Set("Content-Type", "application/hal+json")
		json.NewEncoder(w).Encode(map[string]interface{}{"_embedded": map[string]interface{}{"records": records}})
	}))
	old := horizonclient.DefaultTestNetClient
	horizonclient.DefaultTestNetClient = &horizonclient.Client{HorizonURL: srv.URL + "/", HTTP: srv.Client()}
	t.Cleanup(func() {
		horizonclient.DefaultTestNetClient = old
		srv.Close()
	})
}

// a withdraw that cannot be paid yet must keep the saved height at its block, however far the chain
// moves on, so a restart finds it again
func TestSavedHeightWaitsForUnpaidWithdraw(t *testing.T) {
	r := newRig(t)
	vault := keypair.MustRandom()
	fakeHorizon(t, vault.Address(), common.HexToHash("0xabcd"))
	cfg := &stellar.StellarConfig{StellarNetwork: "testnet", StellarSeed: vault.Seed(), StellarFeeWallet: keypair.MustRandom().Address()}
	wallet, err := stellar.NewWallet(cfg, 50, WithdrawFee, stellar.NewTransactionStorage("testnet", vault.Address()))
	if err != nil {
		t.Fatal(err)
	}
	file := state.NewChainPersistency(filepath.Join(t.TempDir(), "node.json"))
	b := &Bridge{bridgeContract: r.bc, wallet: wallet, blockPersistency: file, config: &BridgeConfig{}}
	if err := b.Start(r.ctx); err != nil {
		t.Fatal(err)
	}
	// the file can be read while it is being written, that read fails and is tried again
	saved := func() uint64 {
		h, err := file.GetHeight()
		if err != nil {
			return 0
		}
		return h.LastHeight
	}
	r.waitLive(5 * time.Second)
	r.wait(5*time.Second, "saved height follows the head while nothing is pending", func() bool {
		r.n.Tick()
		return saved() > testHead
	})

	r.n.Mine(testDest, 100000000, 1, false)
	block := r.n.Head()
	r.n.Advance(5000, true)
	for i := 0; i < 20; i++ {
		r.n.Tick()
		time.Sleep(50 * time.Millisecond)
	}
	r.wait(5*time.Second, "saved height at the block of the unpaid withdraw", func() bool { return saved() == block })
}

// withdrawTx builds the payout the master would ask a signature for
func withdrawTx(t *testing.T, vault, dest, fee string, stroops int64, memo common.Hash) *txnbuild.Transaction {
	asset := txnbuild.CreditAsset{Code: "TFT", Issuer: testDest}
	tx, err := txnbuild.NewTransaction(txnbuild.TransactionParams{
		SourceAccount:        &txnbuild.SimpleAccount{AccountID: vault, Sequence: 1},
		IncrementSequenceNum: true,
		Operations: []txnbuild.Operation{
			&txnbuild.Payment{Destination: dest, Amount: stellar.StroopsToDecimal(stroops - WithdrawFee).String(), Asset: asset, SourceAccount: vault},
			&txnbuild.Payment{Destination: fee, Amount: stellar.StroopsToDecimal(WithdrawFee).String(), Asset: asset, SourceAccount: vault},
		},
		Memo:          txnbuild.MemoHash(memo),
		BaseFee:       txnbuild.MinBaseFee,
		Preconditions: txnbuild.Preconditions{TimeBounds: txnbuild.NewTimeout(300)},
	})
	if err != nil {
		t.Fatal(err)
	}
	return tx
}

func TestSignerValidateWithdrawal(t *testing.T) {
	vault, fee, user := keypair.MustRandom().Address(), keypair.MustRandom().Address(), keypair.MustRandom().Address()
	paid := common.HexToHash("0xabcd")
	fakeHorizon(t, vault, paid)
	r := newRig(t)
	s := &SignerService{bridgeContract: r.bc, stellarWallet: &stellar.Wallet{
		Config:             &stellar.StellarConfig{StellarNetwork: "testnet", StellarFeeWallet: fee},
		TransactionStorage: stellar.NewTransactionStorage("testnet", vault),
	}}
	ctx := context.Background()
	rcv := common.HexToAddress("0x1111")
	other := common.HexToHash("0x2222")
	validate := func(block uint64, receiver common.Address, tx *txnbuild.Transaction) error {
		return s.validateWithdrawal(ctx, multisig.StellarSignRequest{Block: block, Receiver: receiver}, tx)
	}
	block := func(ago uint64) uint64 { return testHead - ago }

	// three withdraws of one receiver in one block, all different, and one of another receiver
	const ago = 50
	var w [3]common.Hash
	amounts := []int64{100000000, 250000000, 400000000}
	dests := []string{user, vault, user}
	for i := range w {
		h, _, _ := r.n.Withdraw(dests[i], amounts[i], 1, ago, testReceiver)
		w[i] = h[0]
	}
	foreign, _, _ := r.n.Withdraw(user, 700000000, 1, ago, other)
	later := r.put(ago - 1)

	t.Run("each withdraw of a block is accepted with its own amount and destination", func(t *testing.T) {
		for i := range w {
			if err := validate(block(ago), rcv, withdrawTx(t, vault, dests[i], fee, amounts[i], w[i])); err != nil {
				t.Errorf("withdraw %d of the block refused: %v", i, err)
			}
		}
	})
	t.Run("amount and destination are checked against the matching event, not the first", func(t *testing.T) {
		if err := validate(block(ago), rcv, withdrawTx(t, vault, dests[1], fee, amounts[0], w[1])); err == nil {
			t.Error("second withdraw accepted with the amount of the first")
		}
		if err := validate(block(ago), rcv, withdrawTx(t, vault, dests[0], fee, amounts[1], w[1])); !errors.Is(err, ErrInvalidTransaction) {
			t.Errorf("second withdraw with the destination of the first: %v, want invalid transaction", err)
		}
		if err := validate(block(ago), rcv, withdrawTx(t, vault, user, fee, amounts[2]+1, w[2])); err == nil {
			t.Error("third withdraw accepted with a higher amount")
		}
	})
	t.Run("a withdraw of another receiver or with an unknown hash is refused", func(t *testing.T) {
		if err := validate(block(ago), rcv, withdrawTx(t, vault, user, fee, 700000000, foreign[0])); !errors.Is(err, ErrInvalidTransaction) {
			t.Errorf("withdraw of another receiver: %v, want invalid transaction", err)
		}
		if err := validate(block(ago), rcv, withdrawTx(t, vault, user, fee, amounts[0], common.HexToHash("0xdead"))); !errors.Is(err, ErrInvalidTransaction) {
			t.Errorf("unknown hash: %v, want invalid transaction", err)
		}
	})
	t.Run("only the requested block is queried", func(t *testing.T) {
		r.n.Set(func(n *fakeeth.Node) { n.LogCalls = nil })
		// the withdraw is one block later than requested, same receiver
		if err := validate(block(ago), rcv, withdrawTx(t, vault, testDest, fee, 100000000, later)); err == nil {
			t.Error("withdraw accepted for another block than the one it is in")
		}
		calls := r.logCalls()
		if len(calls) != 1 || calls[0].From != block(ago) || calls[0].To != block(ago) {
			t.Errorf("eth_getLogs ranges %v, want only block %d", calls, block(ago))
		}
		// on a node with a range limit a withdraw far behind the head can still be validated
		far := r.put(20_000)
		r.n.Set(func(n *fakeeth.Node) { n.MaxRange = 5000 })
		defer r.n.Set(func(n *fakeeth.Node) { n.MaxRange = 0 })
		if err := validate(block(20_000), rcv, withdrawTx(t, vault, testDest, fee, 100000000, far)); err != nil {
			t.Errorf("withdraw 20000 blocks back refused on a node with a 5000 block range limit: %v", err)
		}
	})
	t.Run("age limit", func(t *testing.T) {
		// the fake node has 12 second blocks: 7200 a day
		young, old := r.put(59*7200), r.put(61*7200)
		if err := validate(block(59*7200), rcv, withdrawTx(t, vault, testDest, fee, 100000000, young)); err != nil {
			t.Errorf("59 day old withdraw refused: %v", err)
		}
		err := validate(block(61*7200), rcv, withdrawTx(t, vault, testDest, fee, 100000000, old))
		if !errors.Is(err, ErrInvalidTransaction) || !strings.Contains(err.Error(), "older than 60 days") {
			t.Errorf("61 day old withdraw: %v, want invalid transaction, older than 60 days", err)
		}
	})
	t.Run("a withdraw that was already paid is refused", func(t *testing.T) {
		r.n.WithdrawTx(user, 100000000, 30, testReceiver, paid)
		err := validate(block(30), rcv, withdrawTx(t, vault, user, fee, 100000000, paid))
		if !errors.Is(err, ErrInvalidTransaction) || !strings.Contains(err.Error(), "already executed") {
			t.Errorf("paid withdraw: %v, want invalid transaction, already executed", err)
		}
	})
}
