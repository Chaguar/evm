/*
Copyright IBM Corp. All Rights Reserved.

SPDX-License-Identifier: LGPL-3.0-or-later
*/

package core

import (
	"context"
	"database/sql"
	"fmt"
	"strconv"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"

	fc "github.com/hyperledger/fabric-x-evm/common"
	"github.com/hyperledger/fabric-x-evm/gateway/domain"
	"github.com/hyperledger/fabric-x-evm/gateway/storage"
	"github.com/hyperledger/fabric-x-sdk/blocks"
	"github.com/hyperledger/fabric-x-sdk/state/sqlite"
)

// Chain owns the block storage. It implements blocks.BlockHandler (for block
// ingestion) and core.Store (via the embedded *storage.Store, for API queries).
//
// It computes no state root: every block reports the empty-trie root (see
// docs/COMPATIBILITY.md). gateway/storage/trie stays for the conformance tests,
// which can replay read-write sets into it (-verify_root).
type Chain struct {
	*storage.Store
	db *sql.DB
}

// NewChain opens the SQLite database and returns a ready Chain. dbConnStr uses the
// modernc SQLite DSN format.
// The caller must register the SQLite driver (e.g. _ "modernc.org/sqlite") before calling.
func NewChain(dbConnStr string) (*Chain, error) {
	db, err := sqlite.Open(dbConnStr)
	if err != nil {
		return nil, fmt.Errorf("open db: %w", err)
	}

	blockStore := storage.NewStore(db)
	if err := blockStore.Init(); err != nil {
		db.Close()
		return nil, fmt.Errorf("init block store: %w", err)
	}

	return &Chain{Store: blockStore, db: db}, nil
}

// Handle implements blocks.BlockHandler. The parent hash is read from the store,
// not cached, so it follows the store when blocks are removed (evm_revert) and
// stays right on replay.
//
// Re-delivering an already-stored block is safe: InsertBlock/InsertTransaction/
// InsertLog are all idempotent under replay.
func (c *Chain) Handle(ctx context.Context, b blocks.Block) error {
	logger.Debugf("Chain.Handle() block=%d txs=%d", b.Number, len(b.Transactions))
	ebl, err := ConvertToDomain(b)
	if err != nil {
		// Unrecoverable: a committed tx we cannot parse. Log, debug-panic, then
		// return so release builds stay up while we decide a production policy.
		msg := fmt.Sprintf("Chain.Handle() block=%d convert error: %v", b.Number, err)
		logger.Error(msg)
		fc.DebugPanic(msg)
		return err
	}

	// A transaction the ledger refused wrote nothing and consumed no nonce, so
	// storing a row would publish a status=0 receipt asserting the opposite — see
	// onlyApplied for why that is the one claim we must never make.
	//
	// Only the row is dropped: later handlers convert the block themselves, so
	// DepGraphQueue still sees every outcome and can retry a conflict or release
	// the graph node of a final one.
	ebl.Transactions = onlyApplied(ebl.Transactions, b.Number)

	parent, err := c.parentHash(ctx, b.Number)
	if err != nil {
		msg := fmt.Sprintf("Chain.Handle() block=%d parent hash lookup error: %v", b.Number, err)
		logger.Warn(msg)
		fc.DebugPanic(msg)
		return err
	}
	ebl.ParentHash = parent
	ebl.StateRoot = types.EmptyRootHash[:]

	if err := c.Store.InsertBlock(ctx, ebl); err != nil {
		// The synchronizer retries a failing handler forever, so surface a
		// permanent failure (e.g. a broken chain linkage) loudly in debug builds.
		tip, _ := c.Store.BlockNumber(ctx)
		msg := fmt.Sprintf("Chain.Handle() block=%d parent=%x store-tip=%d insert error: %v", b.Number, ebl.ParentHash, tip, err)
		logger.Warn(msg)
		fc.DebugPanic(msg)
		return err
	}

	logger.Debugf("Chain.Handle() block=%d committed", b.Number)
	return nil
}

// onlyApplied keeps the transactions the ledger actually applied and drops every
// rejection, so that no rejected transaction is ever stored and none can
// therefore be served as a receipt.
//
// The test is Fabric validity, not retriability, because an Ethereum receipt
// makes a claim a rejection cannot satisfy. `status` describes a transaction that
// *ran*: in Ethereum a transaction is in a block if and only if its nonce was
// spent, since the execution specs make nonce agreement a condition of inclusion
// and increment the nonce before execution, revert or out-of-gas notwithstanding.
// A rejected transaction applied no state and consumed no nonce — nonceGate.Observe
// advances only for a Fabric-valid commit — so a status=0 receipt for one tells
// the client its nonce is spent when it is not. The client then does the correct
// Ethereum thing, which is the wrong thing here: it stops retrying that nonce,
// advances to the next, parks behind a gap nothing will fill, and has its queued
// transactions dropped by the gate's reaper after defaultParkedTTL, silently.
//
// Dropping the row makes such a transaction answer null from both
// eth_getTransactionByHash and eth_getTransactionReceipt, which is what
// go-ethereum answers for a transaction that never reached a block, and the only
// Ethereum-shaped state a rejection fits. The client recovers the way it recovers
// from a transaction dropped by a mempool: by resubmitting the same nonce, which
// is still its next one.
//
// Validity rather than "everything except MVCC" also fails closed. The committer
// has two dozen statuses and adds more over time, every one of them not named
// here collapses to StatusMalformed or StatusUnrecognized, and the enum's zero
// value is StatusUnknown — so a predicate that enumerates rejections would
// publish a false receipt for each status nobody thought of, including the ones
// that do not exist yet. Valid() names the single status that must be kept.
//
// A retriable MVCC conflict reaches the same conclusion by a second route: while
// DepGraphQueue tracks it across attempts its hash answers "pending" rather than
// null, which is true, and flips to null once the retry budget is spent and the
// entry is untracked.
//
// Only the row is dropped. Every handler converts the block independently (see
// Gateway.Handle), so the whole block still reaches the queue and the nonce gate
// — required rather than incidental, since a rejection the queue never saw would
// never hand its dependency-graph node back, stranding every transaction queued
// behind its keys for the life of the process.
func onlyApplied(txs []domain.Transaction, blockNum uint64) []domain.Transaction {
	kept := make([]domain.Transaction, 0, len(txs))
	for _, tx := range txs {
		if tx.FabricTxStatus.Valid() {
			kept = append(kept, tx)
			continue
		}
		logRejected(tx, blockNum)
	}
	return kept
}

// logRejected reports a transaction the ledger refused. With the row dropped,
// this line is the only record the gateway keeps of it, so it names the
// transaction, the sender's recovery, and the committer's own code — which
// FabricTxStatus alone cannot give, since it collapses every code at or above 100
// into StatusMalformed.
func logRejected(tx domain.Transaction, blockNum uint64) {
	hash := common.BytesToHash(tx.TxHash).Hex()
	nonce := "unknown"
	if ethTx := tx.ToEthTx(); ethTx != nil {
		nonce = strconv.FormatUint(ethTx.Nonce(), 10)
	}

	// StatusUnknown is the enum's zero value, and the committer's proto documents
	// it as never persisted or reported, so meeting one here means a block path
	// failed to populate a status rather than that a transaction went badly.
	if tx.FabricTxStatus == blocks.StatusUnknown {
		logger.Errorf(
			"[REJECTED-NO-STATUS] tx %s in block %d carries no commit status, which the committer "+
				"documents as impossible, so a block path is broken; treating it as rejected and "+
				"storing no receipt: from=%s nonce=%s fabric_tx=%s",
			hash, blockNum, common.BytesToAddress(tx.FromAddress).Hex(), nonce, tx.FabricTxID)
		return
	}

	logger.Errorf(
		"[REJECTED] tx %s was refused by the ledger in block %d: status=%s code=%d reason=%q "+
			"from=%s nonce=%s fabric_tx=%s\n"+
			"  It applied no state and consumed no nonce, so no receipt is stored and "+
			"eth_getTransactionByHash answers null for it.\n"+
			"  Action: the client must resubmit nonce %s, which is still its next one; the sender's "+
			"later transactions stay parked behind that gap and are dropped %s after they were parked.",
		hash, blockNum, tx.FabricTxStatus, tx.FabricRawCode, tx.FabricReason,
		common.BytesToAddress(tx.FromAddress).Hex(), nonce, tx.FabricTxID,
		nonce, defaultParkedTTL)
}

// parentHash is the hash of block number-1 as the store holds it, or the zero
// hash for the first block (or when the store has no such block).
func (c *Chain) parentHash(ctx context.Context, number uint64) ([]byte, error) {
	zero := make([]byte, common.HashLength)
	if number == 0 {
		return zero, nil
	}
	h, err := c.Store.BlockHash(ctx, number-1)
	if err != nil {
		return nil, err
	}
	if h == nil {
		return zero, nil
	}
	return h, nil
}

// EnsureGenesisBlock inserts an empty block 0 if the store has no blocks yet, so
// eth_getBlockByNumber("latest") is never null before the first transaction commits.
// Real Fabric/fabric-x channels always deliver a genesis block already; this is only
// for backends (like fabrictest) that don't.
func (c *Chain) EnsureGenesisBlock(ctx context.Context) error {
	latest, err := c.Store.LatestBlock(ctx, false)
	if err != nil {
		return err
	}
	if latest != nil {
		return nil
	}

	genesisHash := crypto.Keccak256([]byte("fxevm-testnode-genesis"))
	if err := c.Store.InsertBlock(ctx, domain.Block{
		BlockNumber: 0,
		BlockHash:   genesisHash,
		ParentHash:  make([]byte, common.HashLength),
		StateRoot:   types.EmptyRootHash[:],
	}); err != nil {
		return err
	}
	return nil
}

// Close releases the database.
func (c *Chain) Close() error {
	return c.db.Close()
}

// ConvertToDomain maps a Fabric SDK block to the gateway domain model,
// extracting and decoding the embedded Ethereum transactions.
// This is a standalone function so it can be reused by other components like Gateway.
//
// A convertTransaction failure after endorsement/order/commit is a data integrity
// problem that must not crash the process; callers get an error instead of a panic.
func ConvertToDomain(b blocks.Block) (domain.Block, error) {
	ebl := domain.Block{
		BlockNumber:  b.Number,
		BlockHash:    b.Hash,
		ParentHash:   b.ParentHash,
		Timestamp:    b.Timestamp,
		Transactions: make([]domain.Transaction, 0),
	}

	logIndex := int64(0) // logIndex is the index of the log in the block
	cumulativeGas := uint64(0)
	for _, tx := range b.Transactions {
		// retrieve the Ethereum transaction from the chaincode invocation
		ethTxBytes, ok := fc.EVMTx(tx)
		if !ok {
			// skip non-eth tx
			continue
		}
		succeeded, gasUsed := fc.ExecutionOutcome(tx)
		status := uint8(0)
		if succeeded {
			status = 1
		}
		cumulativeGas += gasUsed

		etx, err := convertTransaction(ethTxBytes, b.Hash, b.Number, tx.Number, tx.ID, status, tx.Status, tx.Event, &logIndex)
		if err != nil {
			return domain.Block{}, fmt.Errorf("convert tx %s in block %d: %w", tx.ID, b.Number, err)
		}
		etx.GasUsed = gasUsed
		etx.CumulativeGasUsed = cumulativeGas
		// Diagnostics only, and the reason the filter in Chain.Handle can name the
		// committer's own code: blocks.Status collapses every code at or above 100
		// into StatusMalformed, so without these the log could not say which.
		etx.FabricRawCode, etx.FabricReason = tx.RawCode, tx.Reason

		ebl.Transactions = append(ebl.Transactions, etx)
	}
	ebl.GasUsed = cumulativeGas

	return ebl, nil
}

// convertTransaction converts an Ethereum transaction to a domain.Transaction.
//
// fabricStatus is the SDK's protocol-neutral commit status, not a ledger-specific
// validation code: it is one blocks.Status whichever path — delivery or notification —
// produced the block. It is the sole record of whether the commit was Fabric-valid,
// there being exactly one valid status.
func convertTransaction(ethTxBytes []byte, blockHash []byte, blockNumber uint64, txIndex int64, txID string, ethStatus uint8, fabricStatus blocks.Status, events []byte, logIndex *int64) (domain.Transaction, error) {
	ethTx := &types.Transaction{}
	if err := ethTx.UnmarshalBinary(ethTxBytes); err != nil {
		return domain.Transaction{}, fmt.Errorf("invalid tx: %w", err)
	}

	var signer types.Signer
	if id := ethTx.ChainId(); id.Sign() > 0 {
		signer = types.LatestSignerForChainID(id)
	} else {
		signer = types.HomesteadSigner{}
	}
	from, err := types.Sender(signer, ethTx)
	if err != nil {
		return domain.Transaction{}, fmt.Errorf("invalid sender: %w", err)
	}
	var to []byte
	var contractAddr []byte
	if ethTx.To() != nil {
		to = ethTx.To().Bytes()
	} else {
		contractAddr = crypto.CreateAddress(from, ethTx.Nonce()).Bytes()
	}

	hash := ethTx.Hash().Bytes()

	var logs []domain.Log
	// transactions with status 0 (revert, execution failure) never emit logs.
	if ethStatus == 1 && len(events) > 0 {
		rawLogs, err := fc.UnmarshalLogs(events)
		if err != nil {
			return domain.Transaction{}, fmt.Errorf("parse logs: %w", err)
		}

		// Convert common.Log to domain.Log with full context
		logs = []domain.Log{}
		for _, l := range rawLogs {
			logs = append(logs, domain.Log{
				BlockNumber: blockNumber,
				BlockHash:   blockHash,
				TxHash:      hash,
				TxIndex:     txIndex,
				LogIndex:    *logIndex,
				Address:     l.Address,
				Topics:      l.Topics,
				Data:        l.Data,
			})
			*logIndex++
		}
	}

	return domain.Transaction{
		TxHash:          hash,
		BlockHash:       blockHash,
		BlockNumber:     blockNumber,
		TxIndex:         txIndex,
		RawTx:           ethTxBytes,
		FromAddress:     from.Bytes(),
		ToAddress:       to,
		ContractAddress: contractAddr,
		Status:          ethStatus,
		FabricTxID:      txID,
		FabricTxStatus:  fabricStatus,
		Logs:            logs,
	}, nil
}
