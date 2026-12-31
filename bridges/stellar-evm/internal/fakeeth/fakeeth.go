// Package fakeeth is a scriptable eth JSON-RPC node for testing the bridge. It is only imported by tests.
// It refuses logs from before Cutoff like a node that pruned its history, and can limit the range of
// eth_getLogs, let it fail, cut connections, jump ahead and reorg.
package fakeeth

import (
	"context"
	"errors"
	"fmt"
	"math/big"
	"net"
	"net/http"
	"sync"
	"time"

	"github.com/ethereum/go-ethereum/accounts/abi"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/rpc"

	"github.com/threefoldfoundation/tft/bridges/stellar-evm/contracts/tokenv1"
)

// Cutoff is where the node pruned its history, like geth with --history.chain postmerge
const Cutoff = 15537394

var Contract = common.HexToAddress("0x4DFe8A53cD9dbA17038cAaDB4cd6743160dAf049")

type Range struct{ From, To uint64 }

// criteria is the filter argument of eth_getLogs and eth_subscribe, as far as the bridge uses it
type criteria struct {
	FromBlock *rpc.BlockNumber `json:"fromBlock"`
	ToBlock   *rpc.BlockNumber `json:"toBlock"`
	Topics    [][]common.Hash  `json:"topics"`
}

type logSub struct {
	ch   chan types.Log
	from uint64
	crit criteria
}

type Node struct {
	mu      sync.Mutex
	head    uint64
	logs    []types.Log
	heads   map[chan *types.Header]bool
	logSubs map[*logSub]bool
	conns   map[net.Conn]bool
	outage  bool
	seq     int64
	abi     *abi.ABI
	fork    byte

	Chain          *Chain // serves calls and transactions, set before Serve; without it they fail
	MaxRange       uint64
	FailLogs       int
	FailLogsFn     func(from, to uint64) error // called under the lock
	HonorFromBlock bool                        // drop live logs below the fromBlock of a subscription, like geth
	Hook           func(ev string)             // called without the lock before blockNumber, getLogs, subscribeLogs
	Stats          map[string]int              // guarded by the lock
	LogCalls       []Range                     // every eth_getLogs range, guarded by the lock
}

func New(head uint64) *Node {
	a, err := tokenv1.TokenMetaData.GetAbi()
	if err != nil {
		panic(err)
	}
	return &Node{head: head, abi: a, heads: map[chan *types.Header]bool{}, logSubs: map[*logSub]bool{}, conns: map[net.Conn]bool{},
		Stats: map[string]int{}}
}

// Set runs f under the node lock, to change options or read records
func (n *Node) Set(f func(n *Node)) {
	n.mu.Lock()
	defer n.mu.Unlock()
	f(n)
}

func (n *Node) Head() uint64 {
	n.mu.Lock()
	defer n.mu.Unlock()
	return n.head
}

func (n *Node) header(num uint64) *types.Header {
	t := time.Now().Unix() - int64(n.head-num)*12
	return &types.Header{Number: new(big.Int).SetUint64(num), Time: uint64(t), Difficulty: new(big.Int), Extra: []byte{}, BaseFee: big.NewInt(1)}
}

func (n *Node) blockHash(num uint64) common.Hash {
	return crypto.Keccak256Hash(append(new(big.Int).SetUint64(num).Bytes(), n.fork))
}

func match(l types.Log, c criteria) bool {
	if len(c.Topics) > 0 && len(c.Topics[0]) > 0 && c.Topics[0][0] != l.Topics[0] {
		return false
	}
	if len(c.Topics) > 1 && len(c.Topics[1]) > 0 {
		for _, t := range c.Topics[1] {
			if t == l.Topics[1] {
				return true
			}
		}
		return false
	}
	return true
}

func (n *Node) deliver(l types.Log) {
	for s := range n.logSubs {
		if match(l, s.crit) && (!n.HonorFromBlock || l.BlockNumber >= s.from) {
			s.ch <- l
		}
	}
}

func (n *Node) notifyHead() {
	h := n.header(n.head)
	for ch := range n.heads {
		select {
		case ch <- h:
		default:
		}
	}
}

// Tick mines one empty block and announces it
func (n *Node) Tick() {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.head++
	n.notifyHead()
}

// Advance moves the head n blocks at once, announcing only the last one if notify is set
func (n *Node) Advance(blocks uint64, notify bool) {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.head += blocks
	if notify {
		n.notifyHead()
	}
}

// Withdraw puts count Withdraw logs of one receiver in the block ago blocks back and returns the tx hashes.
// Logs in the head block are sent to the subscriptions.
func (n *Node) Withdraw(to string, stroops int64, count int, ago uint64, receiver common.Hash) ([]common.Hash, uint64, error) {
	n.mu.Lock()
	defer n.mu.Unlock()
	return n.withdraw(to, stroops, count, n.head-ago, receiver)
}

// WithdrawTx puts one Withdraw log with the given tx hash in the block ago blocks back
func (n *Node) WithdrawTx(to string, stroops int64, ago uint64, receiver common.Hash, tx common.Hash) {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.withdraw(to, stroops, 1, n.head-ago, receiver)
	n.logs[len(n.logs)-1].TxHash = tx
}

func (n *Node) withdraw(to string, stroops int64, count int, block uint64, receiver common.Hash) ([]common.Hash, uint64, error) {
	ev := n.abi.Events["Withdraw"]
	hashes := []common.Hash{}
	for i := 0; i < count; i++ {
		n.seq++
		data, err := ev.Inputs.NonIndexed().Pack(big.NewInt(stroops), to, "stellar")
		if err != nil {
			return nil, 0, err
		}
		l := types.Log{
			Address:     Contract,
			Topics:      []common.Hash{ev.ID, receiver},
			Data:        data,
			BlockNumber: block,
			TxHash:      crypto.Keccak256Hash([]byte(fmt.Sprint(time.Now().UnixNano(), n.seq))),
			BlockHash:   n.blockHash(block),
			Index:       uint(i),
		}
		n.logs = append(n.logs, l)
		if block == n.head {
			n.deliver(l)
		}
		hashes = append(hashes, l.TxHash)
	}
	return hashes, block, nil
}

// Mine mines one block holding count withdraws and announces it. The logs go out before the head
// unless headFirst is set.
func (n *Node) Mine(to string, stroops int64, count int, headFirst bool) []common.Hash {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.head++
	if headFirst {
		n.notifyHead()
	}
	h, _, err := n.withdraw(to, stroops, count, n.head, common.HexToHash("0x1111"))
	if err != nil {
		panic(err)
	}
	if !headFirst {
		n.notifyHead()
	}
	return h
}

// Reorg replaces the last depth blocks: their logs are sent again with removed set and dropped,
// then a withdraw is put in the block newAgo back on the new fork (when to is not empty) and the
// head is announced again. It returns the removed tx hashes and the new one.
func (n *Node) Reorg(depth uint64, to string, stroops int64, newAgo uint64) (removed []common.Hash, added []common.Hash) {
	n.mu.Lock()
	defer n.mu.Unlock()
	first := n.head - depth + 1
	keep := n.logs[:0:0]
	for _, l := range n.logs {
		if l.BlockNumber >= first {
			l.Removed = true
			n.deliver(l)
			removed = append(removed, l.TxHash)
			continue
		}
		keep = append(keep, l)
	}
	n.logs = keep
	n.fork++
	if to != "" {
		block := n.head - newAgo
		h, _, err := n.withdraw(to, stroops, 1, block, common.HexToHash("0x1111"))
		if err != nil {
			panic(err)
		}
		if block != n.head {
			n.deliver(n.logs[len(n.logs)-1])
		}
		added = h
	}
	n.notifyHead()
	return
}

// Outage cuts all connections and refuses new ones while on
func (n *Node) Outage(on bool) {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.outage = on
	if on {
		n.dropConns()
	}
}

// DropConns cuts all connections, new ones are accepted
func (n *Node) DropConns() {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.dropConns()
}

func (n *Node) dropConns() {
	for c := range n.conns {
		c.Close()
		delete(n.conns, c)
	}
}

// LogSubs returns the number of open log subscriptions
func (n *Node) LogSubs() int {
	n.mu.Lock()
	defer n.mu.Unlock()
	return len(n.logSubs)
}

func (n *Node) hook(ev string) {
	n.mu.Lock()
	h := n.Hook
	n.mu.Unlock()
	if h != nil {
		h(ev)
	}
}

// api holds the rpc methods of the eth namespace
type api struct{ n *Node }

func (a api) BlockNumber() hexutil.Uint64 {
	a.n.hook("blockNumber")
	return hexutil.Uint64(a.n.Head())
}

func (a api) ChainId() *hexutil.Big { return (*hexutil.Big)(big.NewInt(31337)) }

func (a api) Syncing() bool { return false }

func (a api) GetBlockByNumber(num rpc.BlockNumber, full bool) *types.Header {
	n := a.n
	n.mu.Lock()
	defer n.mu.Unlock()
	b := n.head
	if num >= 0 {
		b = uint64(num)
	}
	if b > n.head {
		return nil
	}
	return n.header(b)
}

func (a api) GetLogs(c criteria) ([]types.Log, error) {
	n := a.n
	a.n.hook("getLogs")
	n.mu.Lock()
	defer n.mu.Unlock()
	n.Stats["getLogs"]++
	from, to := n.head, n.head
	if c.FromBlock != nil && *c.FromBlock >= 0 {
		from = uint64(*c.FromBlock)
	}
	if c.ToBlock != nil && *c.ToBlock >= 0 {
		to = uint64(*c.ToBlock)
	}
	n.LogCalls = append(n.LogCalls, Range{from, to})
	if from < Cutoff {
		return nil, errors.New("pruned history unavailable")
	}
	if n.MaxRange > 0 && to >= from && to-from+1 > n.MaxRange {
		n.Stats["rangeRefused"]++
		return nil, fmt.Errorf("exceed maximum block range: %d", n.MaxRange)
	}
	if n.FailLogs > 0 && to-from > 100 {
		n.FailLogs--
		n.Stats["getLogsFailed"]++
		return nil, errors.New("temporary failure")
	}
	if n.FailLogsFn != nil {
		if err := n.FailLogsFn(from, to); err != nil {
			n.Stats["getLogsFailed"]++
			return nil, err
		}
	}
	out := []types.Log{}
	for _, l := range n.logs {
		if l.BlockNumber >= from && l.BlockNumber <= to && match(l, c) {
			out = append(out, l)
		}
	}
	return out, nil
}

func (a api) NewHeads(ctx context.Context) (*rpc.Subscription, error) {
	n := a.n
	nt, _ := rpc.NotifierFromContext(ctx)
	sub := nt.CreateSubscription()
	ch := make(chan *types.Header, 100)
	n.mu.Lock()
	n.heads[ch] = true
	n.mu.Unlock()
	go func() {
		for {
			select {
			case h := <-ch:
				nt.Notify(sub.ID, h)
			case <-sub.Err():
				n.mu.Lock()
				delete(n.heads, ch)
				n.mu.Unlock()
				return
			}
		}
	}()
	return sub, nil
}

func (a api) Logs(ctx context.Context, c criteria) (*rpc.Subscription, error) {
	n := a.n
	n.hook("subscribeLogs")
	n.mu.Lock()
	defer n.mu.Unlock()
	if c.FromBlock != nil && *c.FromBlock >= 0 && uint64(*c.FromBlock) < Cutoff {
		n.Stats["logSubRefused"]++
		return nil, errors.New("pruned history unavailable")
	}
	n.Stats["logSubAccepted"]++
	nt, _ := rpc.NotifierFromContext(ctx)
	sub := nt.CreateSubscription()
	s := &logSub{ch: make(chan types.Log, 1000), crit: c, from: n.head}
	if c.FromBlock != nil && *c.FromBlock >= 0 {
		s.from = uint64(*c.FromBlock)
	}
	n.logSubs[s] = true
	go func() {
		for {
			select {
			case l := <-s.ch:
				nt.Notify(sub.ID, l)
			case <-sub.Err():
				n.mu.Lock()
				delete(n.logSubs, s)
				n.mu.Unlock()
				return
			}
		}
	}()
	return sub, nil
}

// listener refuses connections during an outage and remembers open ones, so they can be cut
type listener struct {
	net.Listener
	n *Node
}

func (l listener) Accept() (net.Conn, error) {
	for {
		c, err := l.Listener.Accept()
		if err != nil {
			return nil, err
		}
		l.n.mu.Lock()
		outage := l.n.outage
		if !outage {
			l.n.conns[c] = true
		}
		l.n.mu.Unlock()
		if outage {
			c.Close()
			continue
		}
		return c, nil
	}
}

// Serve starts the websocket rpc server on addr and returns its ws url and a stop function
func (n *Node) Serve(addr string) (string, func(), error) {
	srv := rpc.NewServer()
	if err := srv.RegisterName("eth", api{n}); err != nil {
		return "", nil, err
	}
	l, err := net.Listen("tcp", addr)
	if err != nil {
		return "", nil, err
	}
	hs := &http.Server{Handler: srv.WebsocketHandler([]string{"*"})}
	go hs.Serve(listener{l, n})
	return "ws://" + l.Addr().String(), func() { hs.Close(); srv.Stop() }, nil
}
