/*
Copyright IBM Corp. All Rights Reserved.

SPDX-License-Identifier: LGPL-3.0-or-later
*/

package core

import (
	"context"
	"encoding/json"
	"math"
	"math/big"
	"path/filepath"
	"testing"

	"github.com/ethereum/go-ethereum"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	ethcore "github.com/ethereum/go-ethereum/core"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/eth/filters"
	"github.com/ethereum/go-ethereum/rpc"
	"github.com/hyperledger/fabric-x-evm/api/endorsementpb"
	co "github.com/hyperledger/fabric-x-evm/common"
	gwapi "github.com/hyperledger/fabric-x-evm/gateway/api"
	"github.com/hyperledger/fabric-x-evm/gateway/domain"
	"github.com/hyperledger/fabric-x-sdk/blocks"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// These two tests cover a transaction the committer REJECTED for a reason other
// than an MVCC conflict -- an invalid signature, which is also what an
// endorsement-policy failure is reported as on Fabric-X, confirmed against the
// real network in integration/under_endorsed_test.go.
//
// Before onlyApplied widened its predicate, every query RPC here reported such a
// transaction as mined with a status-0 receipt -- which in Ethereum means
// "included, executed, failed, nonce spent" -- while the nonce gate
// simultaneously held that the nonce had never been spent. The first test now
// pins the whole query surface answering nothing, and the second pins the nonce
// half, so the two halves can never drift apart again.
//
// Run with -v to see the JSON each RPC returns.

// ---- a real EthAPI over a real store ----

// rpcBackend adapts a Chain to gwapi.Backend so the production EthAPI can be
// driven over a real SQLite store. Only the read paths the query RPCs use are
// implemented; committedNonce is what committed state reports for every account,
// standing in for the endorser.
type rpcBackend struct {
	chain          *Chain
	committedNonce uint64
}

func (b *rpcBackend) ChainID(context.Context) (*big.Int, error) {
	return big.NewInt(testChainID), nil
}

func (b *rpcBackend) BlockNumber(ctx context.Context) (uint64, error) {
	return b.chain.Store.BlockNumber(ctx)
}

func (b *rpcBackend) GetBlockByNumber(ctx context.Context, num uint64, full bool) (*domain.Block, error) {
	if num == math.MaxUint64 {
		return b.chain.Store.LatestBlock(ctx, full)
	}
	return b.chain.Store.GetBlockByNumber(ctx, num, full)
}

func (b *rpcBackend) GetBlockByHash(ctx context.Context, hash common.Hash, full bool) (*domain.Block, error) {
	return b.chain.Store.GetBlockByHash(ctx, hash.Bytes(), full)
}

func (b *rpcBackend) BlockNumberByHash(ctx context.Context, hash common.Hash) (*uint64, error) {
	return b.chain.Store.BlockNumberByHash(ctx, hash.Bytes())
}

func (b *rpcBackend) GetBlockTxCountByHash(ctx context.Context, hash common.Hash) (int64, error) {
	return b.chain.Store.GetBlockTxCountByHash(ctx, hash.Bytes())
}

func (b *rpcBackend) GetBlockTxCountByNumber(ctx context.Context, num uint64) (int64, error) {
	return b.chain.Store.GetBlockTxCountByNumber(ctx, num)
}

func (b *rpcBackend) NonceAt(context.Context, common.Address, *big.Int) (uint64, error) {
	return b.committedNonce, nil
}

func (b *rpcBackend) BalanceAt(context.Context, common.Address, *big.Int) (*big.Int, error) {
	return big.NewInt(0), nil
}

func (b *rpcBackend) StorageAt(context.Context, common.Address, common.Hash, *big.Int) ([]byte, error) {
	return nil, nil
}

func (b *rpcBackend) CodeAt(context.Context, common.Address, *big.Int) ([]byte, error) {
	return nil, nil
}

func (b *rpcBackend) TransactionByHash(ctx context.Context, hash common.Hash) (*domain.Transaction, error) {
	return b.chain.Store.GetTransactionByHash(ctx, hash.Bytes())
}

func (b *rpcBackend) GetTransactionByBlockHashAndIndex(
	ctx context.Context, hash common.Hash, idx int64,
) (*domain.Transaction, error) {
	return b.chain.Store.GetTransactionByBlockHashAndIndex(ctx, hash.Bytes(), idx)
}

func (b *rpcBackend) GetTransactionByBlockNumberAndIndex(
	ctx context.Context, num uint64, idx int64,
) (*domain.Transaction, error) {
	return b.chain.Store.GetTransactionByBlockNumberAndIndex(ctx, num, idx)
}

func (b *rpcBackend) GetLogs(ctx context.Context, q domain.LogFilter) ([]domain.Log, error) {
	return b.chain.Store.GetLogs(ctx, q)
}

// Write paths: unreachable from a query, so a call is a test bug rather than a
// case to handle.
func (b *rpcBackend) SendTransaction(context.Context, *types.Transaction) error {
	panic("rpcBackend: SendTransaction is not part of the query surface")
}

func (b *rpcBackend) CallContract(context.Context, ethereum.CallMsg, *big.Int) ([]byte, error) {
	panic("rpcBackend: CallContract is not part of the query surface")
}

func (b *rpcBackend) EstimateGas(context.Context, ethereum.CallMsg, *big.Int) (uint64, error) {
	panic("rpcBackend: EstimateGas is not part of the query surface")
}

// ---- the ledger under test ----

const (
	nonceCommitted = 0 // committed, EVM success
	nonceReverted  = 1 // committed, EVM revert: status 0 and the nonce IS spent
	nonceRejected  = 2 // REJECTED for an invalid signature: status 0 and the nonce is NOT spent
)

// ---- the tests ----

// No query RPC reports a rejected transaction at all, while a genuine EVM revert
// in the same block keeps its status-0 receipt — which is the distinction the
// whole fix turns on, since only one of the two spent its nonce.
func TestRejectedTx_QueryRPCsReportNothing(t *testing.T) {
	ctx := context.Background()
	key := newKey(t)
	from := senderAddr(key)

	type entry struct {
		nonce  uint64
		status blocks.Status
		exec   endorsementpb.ExecutionStatus
	}
	entries := []entry{
		{nonceCommitted, blocks.StatusCommitted, endorsementpb.ExecutionStatus_EXECUTION_STATUS_SUCCESS},
		{nonceReverted, blocks.StatusCommitted, endorsementpb.ExecutionStatus_EXECUTION_STATUS_REVERTED},
		// The committer refused this one. It applied no state and spent no nonce.
		{nonceRejected, blocks.StatusInvalidSignature, endorsementpb.ExecutionStatus_EXECUTION_STATUS_SUCCESS},
	}

	blockHash := common.HexToHash("0xb10c")
	hashes := make([]common.Hash, len(entries))
	btxs := make([]blocks.Transaction, len(entries))
	for i, e := range entries {
		tx := newValidTx(t, key, validTxOpts{nonce: e.nonce})
		raw, err := tx.MarshalBinary()
		require.NoError(t, err)
		hashes[i] = tx.Hash()
		btxs[i] = blocks.Transaction{
			ID:        tx.Hash().Hex(),
			Number:    int64(i),
			Status:    e.status,
			EventName: co.ProposalTypeEVMTx,
			InputArgs: [][]byte{raw},
			Payload:   execPayload(t, e.exec, 21000),
		}
	}

	chain, err := NewChain(filepath.Join(t.TempDir(), "gateway.db"))
	require.NoError(t, err)
	t.Cleanup(func() { _ = chain.Close() })
	require.NoError(t, chain.Handle(ctx, blocks.Block{
		Number:       1,
		Hash:         blockHash.Bytes(),
		Transactions: btxs,
	}))

	// Committed state: nonces 0 and 1 were applied, so the sender's next nonce is
	// 2 -- the very nonce whose receipt claims to have been spent.
	api := gwapi.NewEthAPI(&rpcBackend{chain: chain, committedNonce: nonceRejected})
	// show logs what the RPC actually returns on the wire, and returns it so a
	// test can assert against the marshalled form -- which is the only way to
	// reach a transaction's hash through RPCTransaction, whose tx field is
	// unexported.
	show := func(what string, v any, err error) string {
		t.Helper()
		require.NoError(t, err, what)
		b, mErr := json.Marshal(v)
		require.NoError(t, mErr, what)
		t.Logf("%-46s %s", what, b)
		return string(b)
	}

	// eth_getTransactionByHash: nothing. The same answer go-ethereum gives for a
	// transaction that never reached a block.
	rejectedTx, err := api.GetTransactionByHash(ctx, hashes[2])
	show("eth_getTransactionByHash(rejected)", rejectedTx, err)
	assert.Nil(t, rejectedTx, "a rejected transaction must not be served as if it were mined")

	// eth_getTransactionReceipt: nothing, so no status can be misread as
	// "nonce spent".
	rejectedRcpt, err := api.GetTransactionReceipt(ctx, hashes[2])
	show("eth_getTransactionReceipt(rejected)", rejectedRcpt, err)
	assert.Nil(t, rejectedRcpt)

	// The genuine revert keeps its status-0 receipt: it really did run and really
	// did spend its nonce, so that receipt is honest and must survive the fix.
	revertedRcpt, err := api.GetTransactionReceipt(ctx, hashes[1])
	show("eth_getTransactionReceipt(reverted)", revertedRcpt, err)
	require.NotNil(t, revertedRcpt, "a revert is a committed outcome and keeps its receipt")
	assert.Equal(t, uint64(0), revertedRcpt.Status)

	// And the successful one is untouched.
	committedRcpt, err := api.GetTransactionReceipt(ctx, hashes[0])
	show("eth_getTransactionReceipt(committed)", committedRcpt, err)
	require.NotNil(t, committedRcpt)
	assert.Equal(t, uint64(1), committedRcpt.Status)

	// eth_getTransactionByBlockNumberAndIndex and ...ByBlockHashAndIndex: index 2
	// no longer exists. The kept rows keep their ledger indices, so the sequence
	// is sparse rather than renumbered.
	byNumIdx, err := api.GetTransactionByBlockNumberAndIndex(ctx, rpc.BlockNumber(1), hexutil.Uint(2))
	show("eth_getTransactionByBlockNumberAndIndex(1,2)", byNumIdx, err)
	assert.Nil(t, byNumIdx)

	byHashIdx, err := api.GetTransactionByBlockHashAndIndex(ctx, blockHash, hexutil.Uint(2))
	show("eth_getTransactionByBlockHashAndIndex(bh,2)", byHashIdx, err)
	assert.Nil(t, byHashIdx)

	// eth_getBlockTransactionCountBy*: two, matching what the ledger applied.
	countByNum, err := api.GetBlockTransactionCountByNumber(ctx, rpc.BlockNumber(1))
	show("eth_getBlockTransactionCountByNumber(1)", countByNum, err)
	require.NotNil(t, countByNum)
	assert.Equal(t, hexutil.Uint(2), *countByNum)

	countByHash, err := api.GetBlockTransactionCountByHash(ctx, blockHash)
	show("eth_getBlockTransactionCountByHash(bh)", countByHash, err)
	require.NotNil(t, countByHash)
	assert.Equal(t, hexutil.Uint(2), *countByHash)

	// eth_getBlockByNumber with full transactions: the rejected one is absent.
	blk, err := api.GetBlockByNumber(ctx, rpc.BlockNumber(1), true)
	blkJSON := show("eth_getBlockByNumber(1, full)", blk, err)
	require.NotNil(t, blk)
	assert.NotContains(t, blkJSON, hashes[2].Hex(), "the rejected transaction must not appear in the block")

	// eth_getBlockReceipts: two receipts for the two transactions that applied.
	rcpts, err := api.GetBlockReceipts(ctx, rpc.BlockNumberOrHashWithNumber(rpc.BlockNumber(1)))
	show("eth_getBlockReceipts(1)", rcpts, err)
	assert.Len(t, rcpts, 2)

	// eth_getLogs: unchanged, since a rejected transaction emitted nothing.
	logs, err := api.GetLogs(ctx, filters.FilterCriteria{FromBlock: big.NewInt(1), ToBlock: big.NewInt(1)})
	show("eth_getLogs(block 1)", logs, err)
	assert.Empty(t, logs)

	// eth_getTransactionCount: still 2, and now nothing contradicts it. The
	// rejected transaction's nonce is the sender's next, and no receipt claims
	// otherwise.
	pendingCount, err := api.GetTransactionCount(ctx, from, rpc.BlockNumberOrHashWithNumber(rpc.PendingBlockNumber))
	show("eth_getTransactionCount(from, pending)", pendingCount, err)
	require.NotNil(t, pendingCount)
	assert.Equal(t, hexutil.Uint64(nonceRejected), *pendingCount,
		"the rejected transaction's nonce is still the sender's next one")
}

// The gateway's own nonce gate disagrees with the receipt it published: a
// rejected transaction leaves its nonce available, so the sender must resubmit at
// exactly the nonce the receipt reported as failed.
func TestRejectedTx_NonceIsNotConsumed(t *testing.T) {
	ctx := context.Background()
	key := newKey(t)

	build := func(nonce uint64, status blocks.Status) blocks.Transaction {
		t.Helper()
		tx := newValidTx(t, key, validTxOpts{nonce: nonce})
		raw, err := tx.MarshalBinary()
		require.NoError(t, err)
		return blocks.Transaction{
			ID:        tx.Hash().Hex(),
			Number:    int64(nonce),
			Status:    status,
			EventName: co.ProposalTypeEVMTx,
			InputArgs: [][]byte{raw},
			Payload:   succeededPayload(t),
		}
	}

	// The same block as the RPC test: 0 and 1 applied, 2 rejected.
	domainBlock, err := ConvertToDomain(blocks.Block{
		Number: 1,
		Hash:   common.HexToHash("0xb10c").Bytes(),
		Transactions: []blocks.Transaction{
			build(nonceCommitted, blocks.StatusCommitted),
			build(nonceReverted, blocks.StatusCommitted),
			build(nonceRejected, blocks.StatusInvalidSignature),
		},
	})
	require.NoError(t, err)

	gate, q := newTestGate(newStubState())
	gate.Observe(domainBlock.Transactions)

	// The rejected nonce is still the sender's next: resubmitting it is admitted
	// straight through, which is the recovery the client is never told to perform.
	require.NoError(t, gate.Admit(ctx, newValidTx(t, key, validTxOpts{nonce: nonceRejected})))
	assert.Equal(t, []uint64{nonceRejected}, q.nonces(),
		"the gate still expects the nonce whose receipt said it was spent")

	// Whereas the reverted transaction really did spend its nonce, so resubmitting
	// that one is refused -- the behaviour the rejected transaction's receipt
	// wrongly implies.
	err = gate.Admit(ctx, newValidTx(t, key, validTxOpts{nonce: nonceReverted}))
	require.ErrorIs(t, err, ethcore.ErrNonceTooLow)

	// And the consequence of believing the receipt: a client that advances to the
	// next nonce parks behind a gap that nothing will fill.
	require.NoError(t, gate.Admit(ctx, newValidTx(t, key, validTxOpts{nonce: nonceRejected + 1})))
	assert.Equal(t, []uint64{nonceRejected}, q.nonces(),
		"the follow-on transaction is parked, not enqueued, and the reaper drops it after "+
			defaultParkedTTL.String())
}
