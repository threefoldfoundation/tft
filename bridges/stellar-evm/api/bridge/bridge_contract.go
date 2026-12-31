package bridge

import (
	"context"
	"errors"
	"fmt"
	"math/big"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/ethereum/go-ethereum"
	"github.com/ethereum/go-ethereum/accounts/abi"
	"github.com/ethereum/go-ethereum/accounts/abi/bind"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/ethclient"
	"github.com/ethereum/go-ethereum/event"
	"github.com/ethereum/go-ethereum/log"
	"github.com/ethereum/go-ethereum/rpc"

	"github.com/threefoldfoundation/tft/bridges/stellar-evm/contracts/tokenv1"
	tfeth "github.com/threefoldfoundation/tft/bridges/stellar-evm/eth"
)

const (
	// retryDelay is the delay to retry calls when there are no peers
	retryDelay = time.Second * 15
	// backOffMin is the minimum backoff time when retrying opening subscriptions
	// TODO: wrong docstring
	backOffMax = time.Second * 5
	gasLimit   = 210000
)

// BridgeContract exposes a higher lvl api for specific contract bindings. In case of proxy contracts,
// the bridge needs to use the bindings of the implementation contract, but the address of the proxy.
type BridgeContract struct {
	networkConfig tfeth.NetworkConfiguration // Ethereum network
	networkName   string

	ethc *EthClient

	tftContract *Contract

	// cache some stats in case they might be usefull
	head    *types.Header // Current head header of the bridge
	balance *big.Int      // The current balance of the bridge (note: ethers only!)
	nonce   uint64        // Current pending nonce of the bridge
	price   *big.Int      // Current gas price to issue funds with

	lastHead      atomic.Uint64 // Number of the last head received from the node
	withdrawsLive atomic.Bool   // True while the withdraw subscription is open and caught up

	lock sync.RWMutex // Lock protecting the bridge's internals
}

type Contract struct {
	filter     *tokenv1.TokenFilterer
	transactor *tokenv1.TokenTransactor
	caller     *tokenv1.TokenCaller

	contract *bind.BoundContract
	abi      abi.ABI
}

// GetContractAdress returns the address of this contract
func (bridge *BridgeContract) GetContractAdress() common.Address {
	return bridge.networkConfig.ContractAddress
}

// NewBridgeContract creates a new wrapper for an allready deployed contract
func NewBridgeContract(ethConfig *EthConfig) (*BridgeContract, error) {
	// load correct network config
	networkConfig, err := tfeth.GetEthNetworkConfiguration(ethConfig.EthNetworkName)
	if err != nil {
		return nil, err
	}
	// override contract address if it's provided
	if ethConfig.ContractAddress != "" {
		log.Info("Overriding default token contract", "address", ethConfig.ContractAddress)
		networkConfig.ContractAddress = common.HexToAddress(ethConfig.ContractAddress)
	}

	ethc, err := NewEthClient(LightClientConfig{
		NetworkName:   networkConfig.NetworkName,
		EthUrl:        ethConfig.EthUrl,
		NetworkID:     networkConfig.NetworkID,
		EthPrivateKey: ethConfig.EthPrivateKey,
	})
	if err != nil {
		return nil, err
	}

	tftContract, err := createTft20Contract(networkConfig, ethc.Client)
	if err != nil {
		return nil, err
	}

	return &BridgeContract{
		networkName:   ethConfig.EthNetworkName,
		networkConfig: networkConfig,
		ethc:          ethc,
		tftContract:   tftContract,
	}, nil
}

// TODO: better to just pass the contractaddress instead of the entire configuration
func createTft20Contract(networkConfig tfeth.NetworkConfiguration, client *ethclient.Client) (*Contract, error) {
	log.Info("Creating token contract binding", "address", networkConfig.ContractAddress)
	filter, err := tokenv1.NewTokenFilterer(networkConfig.ContractAddress, client)
	if err != nil {
		return nil, err
	}

	transactor, err := tokenv1.NewTokenTransactor(networkConfig.ContractAddress, client)
	if err != nil {
		return nil, err
	}

	caller, err := tokenv1.NewTokenCaller(networkConfig.ContractAddress, client)
	if err != nil {
		return nil, err
	}

	tft20contract, tft20abi, err := bindTTFT20(networkConfig.ContractAddress, client, client, client)
	if err != nil {
		return nil, err
	}

	return &Contract{
		filter:     filter,
		transactor: transactor,
		caller:     caller,
		contract:   tft20contract,
		abi:        tft20abi,
	}, nil
}

// AccountAddress returns the account address of the bridge contract
func (bridge *BridgeContract) AccountAddress() (common.Address, error) {
	return bridge.ethc.AccountAddress()
}

// EthClient returns the EthClient driving this bridge contract
func (bridge *BridgeContract) EthClient() *EthClient {
	return bridge.ethc
}

// Refresh attempts to retrieve the latest header from the chain and extract the
// associated bridge balance and nonce for connectivity caching.
func (bridge *BridgeContract) Refresh(head *types.Header) error {
	// Ensure a state update does not run for too long
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	// If no header was specified, use the current chain head
	var err error
	if head == nil {
		if head, err = bridge.ethc.HeaderByNumber(ctx, nil); err != nil {
			return err
		}
	}
	// Retrieve the balance, nonce and gas price from the current head
	var (
		nonce   uint64
		price   *big.Int
		balance *big.Int
	)
	if price, err = bridge.ethc.SuggestGasPrice(ctx); err != nil {
		return err
	}
	log.Info("Suggested gas price is now", "price", price)
	if balance, err = bridge.ethc.AccountBalanceAt(ctx, head.Number); err != nil {
		return err
	}
	log.Debug(bridge.ethc.address.Hex())
	// Everything succeeded, update the cached stats
	bridge.lock.Lock()
	bridge.head, bridge.balance = head, balance
	bridge.price, bridge.nonce = price, nonce
	bridge.lock.Unlock()
	return nil
}

// Loop subscribes to new eth heads. If a new head is received, it is passed on the given channel,
// after which the internal stats are updated if no update is already in progress
func (bridge *BridgeContract) Loop(ch chan<- *types.Header) {
	log.Info("Subscribing to eth headers")
	// channel to receive head updates from client on
	heads := make(chan *types.Header, 16)

	sub := event.Resubscribe(backOffMax, func(ctx context.Context) (event.Subscription, error) {
		sub, err := bridge.ethc.SubscribeNewHead(context.Background(), heads)
		if err != nil {
			log.Error("Failed to subscribe to head events", "err", err)
			return nil, err
		}
		return sub, nil
	})

	// subscribe to head upates
	defer sub.Unsubscribe()

	for head := range heads {
		bridge.lastHead.Store(head.Number.Uint64())
		ch <- head
	}
	log.Error("Bridge state update loop ended")
}

// watchOptsFromHead returns watch options that start watchStartMargin blocks before the current head.
// A nil Start makes the ethclient send fromBlock 0x0, which a node that pruned its pre-merge history
// rejects with "pruned history unavailable". A log subscription only delivers new events anyway, but
// the node drops logs below fromBlock, so the margin keeps a reorg right after subscribing visible.
func (bridge *BridgeContract) watchOptsFromHead(ctx context.Context) (*bind.WatchOpts, error) {
	head, err := bridge.blockNumber(ctx)
	if err != nil {
		return nil, err
	}
	start := watchStart(head)
	return &bind.WatchOpts{Context: ctx, Start: &start}, nil
}

// WithdrawsLive returns true while the withdraw subscription is open and its catch-up scan finished
func (bridge *BridgeContract) WithdrawsLive() bool {
	return bridge.withdrawsLive.Load()
}

// blockNumber returns the current head, bounded by ethCallTimeout
func (bridge *BridgeContract) blockNumber(ctx context.Context) (uint64, error) {
	ctx, cancel := context.WithTimeout(ctx, ethCallTimeout)
	defer cancel()
	return bridge.ethc.BlockNumber(ctx)
}

// CheckWithdrawBlockAge returns an error wrapping ErrWithdrawTooOld if the given block is older than MaxWithdrawAge
func (bridge *BridgeContract) CheckWithdrawBlockAge(ctx context.Context, block uint64) error {
	ctx, cancel := context.WithTimeout(ctx, ethCallTimeout)
	defer cancel()
	header, err := bridge.ethc.HeaderByNumber(ctx, new(big.Int).SetUint64(block))
	if err != nil {
		return err
	}
	return checkBlockAge(block, time.Unix(int64(header.Time), 0), time.Now(), MaxWithdrawAge)
}

// SubscribeTransfers subscribes to new Transfer events on the given contract. This call blocks
// and prints out info about any transfer as it happened
func (bridge *BridgeContract) SubscribeTransfers() error {
	sink := make(chan *tokenv1.TokenTransfer)

	sub := event.Resubscribe(backOffMax, func(ctx context.Context) (event.Subscription, error) {
		opts, err := bridge.watchOptsFromHead(ctx)
		if err != nil {
			log.Error("Failed to get the current block for the transfer subscription", "err", err)
			return nil, err
		}
		sub, err := bridge.tftContract.filter.WatchTransfer(opts, sink, nil, nil)
		if err != nil {
			log.Error("Failed to subscribe to transfer events", "err", err)
			return nil, err
		}
		return sub, nil
	})

	defer sub.Unsubscribe()
	for {
		select {
		case err := <-sub.Err():
			return err
		case transfer := <-sink:
			log.Debug("Noticed transfer event", "from", transfer.From, "to", transfer.To, "amount", transfer.Tokens)
		}
	}
}

// SubscribeMint subscribes to new Mint events on the given contract. This call blocks
// and prints out info about any mint as it happened
func (bridge *BridgeContract) SubscribeMint() error {
	sink := make(chan *tokenv1.TokenMint)

	sub := event.Resubscribe(backOffMax, func(ctx context.Context) (event.Subscription, error) {
		opts, err := bridge.watchOptsFromHead(ctx)
		if err != nil {
			log.Error("Failed to get the current block for the mint subscription", "err", err)
			return nil, err
		}
		sub, err := bridge.tftContract.filter.WatchMint(opts, sink, nil, nil)
		if err != nil {
			log.Error("Failed to subscribe to transfer events", "err", err)
			return nil, err
		}
		return sub, nil
	})

	defer sub.Unsubscribe()
	for {
		select {
		case err := <-sub.Err():
			return err
		case mint := <-sink:
			log.Info("Noticed mint event", "receiver", mint.Receiver, "amount", mint.Tokens, "TFT tx id", mint.Txid)
		}
	}
}

// WithdrawEvent holds relevant information about a withdraw event
type WithdrawEvent struct {
	receiver           common.Address
	amount             *big.Int
	blockchain_address string
	network            string
	txHash             common.Hash
	blockHash          common.Hash
	blockHeight        uint64
	raw                []byte
}

// Receiver of the withdraw
func (w WithdrawEvent) Receiver() common.Address {
	return w.receiver
}

// Amount withdrawn
func (w WithdrawEvent) Amount() *big.Int {
	return w.amount
}

// Blockchain address to withdraw to
func (w WithdrawEvent) BlockchainAddress() string {
	return w.blockchain_address
}

// Network to withdraw to
func (w WithdrawEvent) Network() string {
	return w.network
}

// TxHash hash of the transaction
func (w WithdrawEvent) TxHash() common.Hash {
	return w.txHash
}

// BlockHash of the containing block
func (w WithdrawEvent) BlockHash() common.Hash {
	return w.blockHash
}

// BlockHeight of the containing block
func (w WithdrawEvent) BlockHeight() uint64 {
	return w.blockHeight
}

// SubscribeWithdraw sends the Withdraw events from startHeight onwards on wc: first the ones already
// in the chain, then new ones as they happen. This call blocks.
//
// A log subscription only delivers events from the moment it is opened. Each time it is (re)opened,
// the live stream is started first and the blocks from the scan start up to the head are scanned after
// that, so the scan overlaps the start of the stream and nothing falls in between. See withdrawScanState
// for how the scan start moves. Events seen twice are harmless: the withdraw loop keys them by tx hash
// and the Stellar payment is skipped when a transaction with the same memo already exists.
func (bridge *BridgeContract) SubscribeWithdraw(ctx context.Context, wc chan<- WithdrawEvent, startHeight uint64) error {
	log.Info("Subscribing to withdraw events", "start height", startHeight)
	sink := make(chan *tokenv1.TokenWithdraw)

	state := withdrawScanState{scanFrom: startHeight}
	sub := event.Resubscribe(backOffMax, func(subCtx context.Context) (event.Subscription, error) {
		bridge.withdrawsLive.Store(false)
		scanFrom := state.beginSubscribe(bridge.lastHead.Load())

		watchOpts, err := bridge.watchOptsFromHead(subCtx)
		if err != nil {
			log.Error("Failed to get the current block for the withdraw subscription", "err", err)
			return nil, err
		}
		sub, err := bridge.WatchWithdraw(watchOpts, sink, nil)
		if err != nil {
			log.Error("Subscribing to withdraw events failed", "err", err)
			return nil, err
		}
		head, err := bridge.blockNumber(subCtx)
		if err != nil {
			sub.Unsubscribe()
			log.Error("Failed to get the current block for the withdraw catch-up scan", "err", err)
			return nil, err
		}
		if err := state.checkHead(head); err != nil {
			sub.Unsubscribe()
			log.Error("Not watching withdraws yet", "err", err)
			return nil, err
		}
		next, err := bridge.FilterWithdraw(ctx, wc, scanFrom, head)
		state.scanned(next)
		if err != nil {
			sub.Unsubscribe()
			return nil, err
		}
		// the subscription may have ended while scanning, then events after it ended were not delivered
		select {
		case err := <-sub.Err():
			sub.Unsubscribe()
			log.Error("Withdraw subscription ended during the catch-up scan", "err", err)
			return nil, fmt.Errorf("withdraw subscription ended during the catch-up scan: %v", err)
		default:
		}
		state.setLive()
		bridge.withdrawsLive.Store(true)
		log.Info("Watching withdraw events", "scanned up to", head)
		return sub, nil
	})

	defer sub.Unsubscribe()
	for {
		select {
		case err := <-sub.Err():
			bridge.withdrawsLive.Store(false)
			return fmt.Errorf("withdraw subscription ended: %v", err)
		case <-ctx.Done():
			return ctx.Err()
		case withdraw := <-sink:
			if withdraw.Raw.Removed {
				// ignore removed events
				continue
			}
			log.Debug("Noticed withdraw event", "receiver", withdraw.Receiver, "amount", withdraw.Tokens)
			select {
			case wc <- newWithdrawEvent(withdraw):
			case <-ctx.Done():
				return ctx.Err()
			}
		}
	}
}

// newWithdrawEvent converts a contract Withdraw event to a WithdrawEvent
func newWithdrawEvent(withdraw *tokenv1.TokenWithdraw) WithdrawEvent {
	return WithdrawEvent{
		receiver:           withdraw.Receiver,
		amount:             withdraw.Tokens,
		txHash:             withdraw.Raw.TxHash,
		blockHash:          withdraw.Raw.BlockHash,
		blockHeight:        withdraw.Raw.BlockNumber,
		blockchain_address: withdraw.BlockchainAddress,
		network:            withdraw.Network,
		raw:                withdraw.Raw.Data,
	}
}

// WatchWithdraw is a free log subscription operation binding the contract event 0x884edad9ce6fa2440d8a54cc123490eb96d2768479d49ff9c7366125a9424364.
//
// Solidity: e Withdraw(receiver indexed address, tokens uint256)
//
// This method is copied from the generated bindings and slightly modified, so we can add logic to stay backwards compatible with the old withdraw event signature
// TODO: is the copy still needed or can we simply use the generated bindings?
func (bridge *BridgeContract) WatchWithdraw(opts *bind.WatchOpts, sink chan<- *tokenv1.TokenWithdraw, receiver []common.Address) (event.Subscription, error) {

	var receiverRule []interface{}
	for _, receiverItem := range receiver {
		receiverRule = append(receiverRule, receiverItem)
	}

	logs, sub, err := bridge.tftContract.contract.WatchLogs(opts, "Withdraw", receiverRule)
	if err != nil {
		return nil, err
	}
	return event.NewSubscription(func(quit <-chan struct{}) error {
		defer sub.Unsubscribe()
		for {
			select {
			case log := <-logs:
				// New log arrived, parse the event and forward to the user
				event := new(tokenv1.TokenWithdraw)
				if err := bridge.tftContract.contract.UnpackLog(event, "Withdraw", log); err != nil {
					return err
				}
				event.Raw = log

				select {
				case sink <- event:
				case err := <-sub.Err():
					return err
				case <-quit:
					return nil
				}
			case err := <-sub.Err():
				return err
			case <-quit:
				return nil
			}
		}
	}), nil
}

// FilterWithdraw sends the Withdraw events between startHeight and endHeight (both included) on wc.
// The range is queried in chunks of withdrawScanChunk blocks, so nodes with a maximum eth_getLogs range
// can serve it. It returns the first block that was not scanned yet: endHeight+1 when all chunks are
// done, or the start of the failed chunk together with the error.
func (bridge *BridgeContract) FilterWithdraw(ctx context.Context, wc chan<- WithdrawEvent, startHeight uint64, endHeight uint64) (uint64, error) {
	ranges := chunkRanges(startHeight, endHeight, withdrawScanChunk)
	if len(ranges) == 0 {
		return startHeight, nil
	}
	log.Info("Filtering to withdraw events", "start height", startHeight, "end height", endHeight)
	for _, r := range ranges {
		if err := bridge.filterWithdrawRange(ctx, wc, r.from, r.to); err != nil {
			log.Error("filtering withdraw events failed", "from", r.from, "to", r.to, "err", err)
			return r.from, err
		}
	}
	return endHeight + 1, nil
}

// filterWithdrawRange sends the Withdraw events between from and to (both included) on wc.
// Only the eth_getLogs call is bounded by ethCallTimeout: sending on wc can take longer while
// the bridge is paying out, so that only stops when ctx is done.
func (bridge *BridgeContract) filterWithdrawRange(ctx context.Context, wc chan<- WithdrawEvent, from uint64, to uint64) error {
	callCtx, cancel := context.WithTimeout(ctx, ethCallTimeout)
	defer cancel()
	withdrawEvent, err := bridge.tftContract.filter.FilterWithdraw(&bind.FilterOpts{Start: from, End: &to, Context: callCtx}, nil)
	if err != nil {
		return err
	}
	defer withdrawEvent.Close()

	for withdrawEvent.Next() {
		log.Info("Withdraw event found", "tx", withdrawEvent.Event.Raw.TxHash, "height", withdrawEvent.Event.Raw.BlockNumber)
		select {
		case wc <- newWithdrawEvent(withdrawEvent.Event):
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	return withdrawEvent.Error()
}

func (bridge *BridgeContract) Mint(receiver tfeth.ERC20Address, amount *big.Int, txID string, signatures []tokenv1.Signature) error {
	err := bridge.mint(receiver, amount, txID, signatures)
	for IsNoPeerErr(err) {
		log.Warn("no peers while trying to mint, retrying...")
		time.Sleep(retryDelay)
		err = bridge.mint(receiver, amount, txID, signatures)
	}
	return err
}

func (bridge *BridgeContract) mint(receiver tfeth.ERC20Address, amount *big.Int, txID string, signatures []tokenv1.Signature) error {
	log.Info("Calling mint function in contract")
	if amount == nil {
		return errors.New("invalid amount")
	}

	accountAddress, err := bridge.ethc.AccountAddress()
	if err != nil {
		return err
	}

	gas, err := bridge.ethc.SuggestGasPrice(context.TODO())
	if err != nil {
		return err
	}

	ctx, cancel := context.WithTimeout(context.TODO(), time.Minute*6)
	defer cancel()
	opts := &bind.TransactOpts{
		Context: ctx, From: accountAddress,
		Signer: bridge.getSignerFunc(),
		Value:  nil, Nonce: nil, GasLimit: gasLimit, GasPrice: gas,
		NoSend: true,
	}

	tx, err := bridge.tftContract.transactor.MintTokens(opts, common.Address(receiver), amount, txID, signatures)
	if err != nil {
		return err
	}

	// A mint that would revert is not sent, so retrying it does not cost gas
	_, err = bridge.ethc.CallContract(ctx, ethereum.CallMsg{From: accountAddress, To: tx.To(), Gas: tx.Gas(), Data: tx.Data()}, nil)
	if err != nil {
		if reason := bridge.tftContract.revertReason(err); reason != "" {
			return fmt.Errorf("mint not sent, the call fails: %w: %s", err, reason)
		}
		return err
	}

	log.Info("Submitting transaction to token contract", "tokenaddress", bridge.networkConfig.ContractAddress)
	if err := bridge.ethc.SendTransaction(ctx, tx); err != nil {
		return err
	}

	// Wait for the transaction to be mined
	r, e := bind.WaitMined(ctx, bridge.ethc, tx)
	if e != nil {
		return e
	}

	log.Debug("Transaction mined", "tx", tx.Hash().Hex(), "block", r.BlockNumber, "gas", r.GasUsed, "status", r.Status)
	if r.Status != types.ReceiptStatusSuccessful {
		return fmt.Errorf("mint transaction %s reverted", tx.Hash().Hex())
	}

	return nil
}

// revertReason decodes the custom contract error in a failed call, nodes return it only as data.
// It returns "" if there is none.
func (c *Contract) revertReason(err error) string {
	var dataErr rpc.DataError
	if !errors.As(err, &dataErr) {
		return ""
	}
	data, _ := dataErr.ErrorData().(string)
	for name, abiErr := range c.abi.Errors {
		if args, err := abiErr.Unpack(common.FromHex(data)); err == nil {
			return fmt.Sprintf("%s%v", name, args)
		}
	}
	return ""
}

func (bridge *BridgeContract) IsMintTxID(txID string) (bool, error) {
	res, err := bridge.isMintTxID(txID)
	for IsNoPeerErr(err) {
		log.Warn("no peers while trying to check mint txid, retrying...")
		time.Sleep(retryDelay)
		res, err = bridge.isMintTxID(txID)
	}
	return res, err
}

func (bridge *BridgeContract) GetRequiresSignatureCount() (*big.Int, error) {
	log.Debug("Calling GetRequiresSignatureCountr")
	ctx, cancel := context.WithTimeout(context.Background(), time.Second*30)
	defer cancel()
	opts := &bind.CallOpts{Context: ctx}
	return bridge.tftContract.caller.GetSignaturesRequired(opts)
}

// GetSigners returns the list of signers for the contract
func (bridge *BridgeContract) GetSigners() ([]common.Address, error) {
	log.Debug("Calling GetSigners")
	ctx, cancel := context.WithTimeout(context.Background(), time.Second*30)
	defer cancel()
	opts := &bind.CallOpts{Context: ctx}
	return bridge.tftContract.caller.GetSigners(opts)
}

func (bridge *BridgeContract) isMintTxID(txID string) (bool, error) {
	log.Debug("Calling isMintID")
	ctx, cancel := context.WithTimeout(context.Background(), time.Second*30)
	defer cancel()
	opts := &bind.CallOpts{Context: ctx}
	return bridge.tftContract.caller.IsMintID(opts, txID)
}

func (bridge *BridgeContract) getSignerFunc() bind.SignerFn {
	return func(address common.Address, tx *types.Transaction) (*types.Transaction, error) {
		accountAddress, err := bridge.ethc.AccountAddress()
		if err != nil {
			return nil, err
		}
		if address != accountAddress {
			return nil, errors.New("not authorized to sign this account")
		}
		networkID := int64(bridge.networkConfig.NetworkID)
		return bridge.ethc.SignTx(tx, big.NewInt(networkID))
	}
}

func (bridge *BridgeContract) CreateTokenSignature(receiver common.Address, amount int64, txid string) (tokenv1.Signature, error) {
	bytes, err := AbiEncodeArgs(receiver, big.NewInt(amount), txid)
	if err != nil {
		return tokenv1.Signature{}, err
	}

	signature, err := bridge.ethc.Sign(bytes)
	if err != nil {
		return tokenv1.Signature{}, err
	}

	if len(signature) != 65 {
		return tokenv1.Signature{}, errors.New("invalid signature length")
	}

	v := signature[64]
	if v < 27 {
		v = v + 27
	}
	return tokenv1.Signature{
		V: v,
		R: [32]byte(signature[:32]),
		S: [32]byte(signature[32:64]),
	}, nil

}

// bindTTFT20 binds a generic wrapper to an already deployed contract.
//
// This method is copied from the generated bindings as a convenient way to get a *bind.Contract, as this is needed to implement the WatchWithdraw function ourselves
func bindTTFT20(address common.Address, caller bind.ContractCaller, transactor bind.ContractTransactor, filterer bind.ContractFilterer) (*bind.BoundContract, abi.ABI, error) {
	parsed, err := abi.JSON(strings.NewReader(tokenv1.TokenABI))
	if err != nil {
		return nil, parsed, err
	}
	return bind.NewBoundContract(address, parsed, caller, transactor, filterer), parsed, nil
}
