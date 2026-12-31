package fakeeth

import (
	"context"
	"crypto/ecdsa"
	_ "embed"
	"errors"
	"math/big"
	"sync"

	"github.com/ethereum/go-ethereum"
	"github.com/ethereum/go-ethereum/accounts/abi/bind"
	"github.com/ethereum/go-ethereum/accounts/abi/bind/backends"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/core"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/params"

	"github.com/threefoldfoundation/tft/bridges/stellar-evm/contracts/tokenv1"
)

// tftBin is solidity/contracts/tokenV1.sol compiled with solc 0.8.19 (--bin --no-cbor-metadata, no
// optimizer) and OpenZeppelin contracts 4.8.3
//
//go:embed TFT.bin
var tftBin string

var errNoChain = errors.New("this node has no chain")

// Chain is a simulated chain with the real token contract, used for mints. Every transaction sent to it
// is mined in its own block at once, unless Hold is called.
type Chain struct {
	Backend  *backends.SimulatedBackend
	Token    *tokenv1.Token
	Contract common.Address
	owner    *ecdsa.PrivateKey

	mu         sync.Mutex
	hold       bool
	beforeMine func()
	sendErr    error
	sent       []*types.Transaction
}

// NewChain deploys the contract and gives the funded addresses ETH
func NewChain(funded ...common.Address) (*Chain, error) {
	owner, err := crypto.GenerateKey()
	if err != nil {
		return nil, err
	}
	alloc := core.GenesisAlloc{}
	for _, a := range append(funded, crypto.PubkeyToAddress(owner.PublicKey)) {
		alloc[a] = core.GenesisAccount{Balance: new(big.Int).Mul(big.NewInt(1000), big.NewInt(params.Ether))}
	}
	c := &Chain{Backend: backends.NewSimulatedBackend(alloc, 30_000_000), owner: owner}
	abi, err := tokenv1.TokenMetaData.GetAbi()
	if err != nil {
		return nil, err
	}
	err = c.AsOwner(func(opts *bind.TransactOpts) (*types.Transaction, error) {
		addr, tx, _, err := bind.DeployContract(opts, *abi, common.FromHex(tftBin), c.Backend)
		c.Contract = addr
		return tx, err
	})
	if err != nil {
		return nil, err
	}
	c.Token, err = tokenv1.NewToken(c.Contract, c.Backend)
	return c, err
}

// AsOwner mines the transaction that f sends as the contract owner. It is not in Sent.
func (c *Chain) AsOwner(f func(opts *bind.TransactOpts) (*types.Transaction, error)) error {
	opts, err := bind.NewKeyedTransactorWithChainID(c.owner, c.Backend.Blockchain().Config().ChainID)
	if err != nil {
		return err
	}
	tx, err := f(opts)
	if err != nil {
		return err
	}
	c.Backend.Commit()
	if status, _ := c.Status(tx.Hash()); status != types.ReceiptStatusSuccessful {
		return errors.New("transaction of the contract owner reverted")
	}
	return nil
}

// SetSigners sets the signers of the contract
func (c *Chain) SetSigners(signers []common.Address, required int64) error {
	return c.AsOwner(func(opts *bind.TransactOpts) (*types.Transaction, error) {
		return c.Token.SetSigners(opts, signers, big.NewInt(required))
	})
}

// Hold leaves the transactions sent from now on pending until Mine
func (c *Chain) Hold() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.hold = true
}

// Mine mines the pending transactions in one block and ends Hold
func (c *Chain) Mine() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.hold = false
	c.Backend.Commit()
}

// BeforeMine runs f once, when the next transaction was sent and before it is mined
func (c *Chain) BeforeMine(f func()) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.beforeMine = f
}

// FailSend refuses the next transaction with err
func (c *Chain) FailSend(err error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.sendErr = err
}

// Sent returns the transactions the node accepted
func (c *Chain) Sent() []*types.Transaction {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]*types.Transaction{}, c.sent...)
}

// Status returns the receipt status of a transaction and if it is mined
func (c *Chain) Status(tx common.Hash) (uint64, bool) {
	r, err := c.Backend.TransactionReceipt(context.Background(), tx)
	if err != nil || r == nil {
		return 0, false
	}
	return r.Status, true
}

func (c *Chain) send(ctx context.Context, tx *types.Transaction) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if err := c.sendErr; err != nil {
		c.sendErr = nil
		return err
	}
	if f := c.beforeMine; f != nil {
		c.beforeMine = nil
		f()
	}
	if err := c.Backend.SendTransaction(ctx, tx); err != nil {
		return err
	}
	c.sent = append(c.sent, tx)
	if !c.hold {
		c.Backend.Commit()
	}
	return nil
}

// callArgs is the first argument of eth_call, as far as ethclient sends it
type callArgs struct {
	From common.Address  `json:"from"`
	To   *common.Address `json:"to"`
	Gas  hexutil.Uint64  `json:"gas"`
	Data hexutil.Bytes   `json:"data"`
}

func (a api) Call(ctx context.Context, args callArgs, block string) (hexutil.Bytes, error) {
	if a.n.Chain == nil {
		return nil, errNoChain
	}
	return a.n.Chain.Backend.CallContract(ctx, ethereum.CallMsg{From: args.From, To: args.To, Gas: uint64(args.Gas), Data: args.Data}, nil)
}

func (a api) GasPrice(ctx context.Context) (*hexutil.Big, error) {
	if a.n.Chain == nil {
		return nil, errNoChain
	}
	price, err := a.n.Chain.Backend.SuggestGasPrice(ctx)
	return (*hexutil.Big)(price), err
}

func (a api) GetTransactionCount(ctx context.Context, account common.Address, block string) (hexutil.Uint64, error) {
	if a.n.Chain == nil {
		return 0, errNoChain
	}
	nonce, err := a.n.Chain.Backend.PendingNonceAt(ctx, account)
	return hexutil.Uint64(nonce), err
}

func (a api) SendRawTransaction(ctx context.Context, raw hexutil.Bytes) (common.Hash, error) {
	if a.n.Chain == nil {
		return common.Hash{}, errNoChain
	}
	tx := new(types.Transaction)
	if err := tx.UnmarshalBinary(raw); err != nil {
		return common.Hash{}, err
	}
	return tx.Hash(), a.n.Chain.send(ctx, tx)
}

func (a api) GetTransactionReceipt(ctx context.Context, tx common.Hash) (*types.Receipt, error) {
	if a.n.Chain == nil {
		return nil, errNoChain
	}
	r, err := a.n.Chain.Backend.TransactionReceipt(ctx, tx)
	if errors.Is(err, ethereum.NotFound) {
		return nil, nil
	}
	return r, err
}
