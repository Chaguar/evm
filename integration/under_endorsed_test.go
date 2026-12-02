/*
Copyright IBM Corp. All Rights Reserved.

SPDX-License-Identifier: LGPL-3.0-or-later
*/

package integration

import (
	"encoding/json"
	"net"
	"testing"
	"time"

	ethcommon "github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/params"
	"github.com/hyperledger/fabric-x-evm/common"
	"github.com/hyperledger/fabric-x-evm/gateway/app"
	"github.com/hyperledger/fabric-x-evm/gateway/config"
	"github.com/hyperledger/fabric-x-evm/gateway/core"
	"github.com/hyperledger/fabric-x-evm/gateway/domain"
	"github.com/hyperledger/fabric-x-evm/integration/contracts"
	"github.com/hyperledger/fabric-x-sdk/blocks"
	"github.com/hyperledger/fabric-x-sdk/identity"
)

// underEndorsedListen is its own port so this gateway cannot collide with the
// correctly-endorsed one in testTwoOfTwoEndorsementGRPC, which uses 8546.
const underEndorsedListen = "0.0.0.0:8547"

// buildUnderEndorsedGatewayApp starts a gateway on the 2-of-2 topology with one
// deliberate defect: org2 is never asked to endorse, so every transaction it
// submits carries one signature where the namespace policy requires two.
//
// It reuses fabx-2of2.yaml rather than copying it, so the namespace, the crypto
// material, the committer and the orderer are all that file's and the two cannot
// drift apart. The experiment is the single assignment below, which is also why
// it is here in Go rather than expressed as an absence in a second YAML file.
func buildUnderEndorsedGatewayApp(t *testing.T) (*app.App, *params.ChainConfig) {
	t.Helper()

	const base = "fabx-2of2.yaml"
	cfg, err := config.Load(base)
	if err != nil {
		t.Fatalf("load %s: %v", base, err)
	}
	if len(cfg.Gateway.Endorsers) == 0 {
		t.Fatalf("%s: expected a remote endorser to remove; the topology has changed and this "+
			"test no longer under-endorses anything", base)
	}

	cfg.Gateway.Endorsers = nil // <- the whole experiment

	// Bookkeeping so two gateways can coexist in one test binary, and so this one
	// needs no pre-allocated listener for an endorser nobody dials.
	cfg.Gateway.Listen = underEndorsedListen
	cfg.Gateway.Database.ConnString = "file:gateway-underendorsed.db?mode=memory&cache=shared"
	if cfg.Endorser != nil {
		cfg.Endorser.Server = nil
	}

	gwSigner, err := identity.SignerFromMSP(cfg.Gateway.Identity.MSPDir, cfg.Gateway.Identity.MspID)
	if err != nil {
		t.Fatalf("gateway signer: %v", err)
	}

	application, err := app.NewWithSigner(t.Context(), cfg, gwSigner)
	if err != nil {
		t.Fatalf("build under-endorsed gateway: %v", err)
	}

	ctx := t.Context()
	go func() {
		if err := application.Run(ctx); err != nil && ctx.Err() == nil {
			t.Logf("under-endorsed gateway exited: %v", err)
		}
	}()

	// Run starts the HTTP listener only after WaitUntilSynced returns and the
	// worker pool is up, so a successful dial is the readiness signal. Without
	// this the test submits into a gateway that is still catching up, and the
	// transaction is observed as pending rather than resolved.
	_, listenPort, err := net.SplitHostPort(cfg.Gateway.Listen)
	if err != nil {
		t.Fatalf("parse gateway.listen %q: %v", cfg.Gateway.Listen, err)
	}
	waitForTCP(t, net.JoinHostPort("127.0.0.1", listenPort))

	return application, common.BuildChainConfig(cfg.Network.ChainID)
}

// testUnderEndorsedTxReportedAsMined is the real-network counterpart to
// TestRejectedTx_QueryRPCsReportItAsMined in gateway/core: it produces a
// genuinely invalid transaction by endorsing it with one org where the namespace
// policy demands two, lets the real committer refuse it, and then asks the
// gateway what it thinks happened.
//
// The committer reports an endorsement-policy failure as
// blocks.StatusInvalidSignature (the Fabric-X committer does not distinguish a
// policy failure from a bad creator signature), which is not an MVCC conflict,
// so Chain.Handle stores a row for it and every query RPC reports the
// transaction as mined with a status-0 receipt — while the sender's nonce was
// never consumed, because nonceGate.Observe advances only on a Fabric-valid
// commit.
//
// What this test pins that the unit test cannot: that the committer really does
// refuse a one-signature transaction under a two-signature policy, and really
// does report it with a status the gateway treats as "final failure".
func testUnderEndorsedTxReportedAsMined(t *testing.T) {
	ctx := t.Context()

	application, chainConfig := buildUnderEndorsedGatewayApp(t)
	gw := application.Gateway()

	ethClient, err := NewEthClient(contracts.HelloMetaData, chainConfig)
	if err != nil {
		t.Fatal(err)
	}
	sender := ethClient.Address()

	nonceBefore, err := gw.NonceAt(ctx, sender, nil)
	if err != nil {
		t.Fatalf("NonceAt before submitting: %v", err)
	}

	ec, err := NewNativeEthClient(gw)
	if err != nil {
		t.Fatal(err)
	}

	// Build and submit a transaction. The gateway accepts it and returns a hash:
	// nothing on the submission path can know the policy will refuse it, because
	// only the committer evaluates the policy.
	tx, _, err := ethClient.txForDeploy(ctx, gw)
	if err != nil {
		t.Fatal(err)
	}
	if err := ec.SendTransaction(ctx, tx); err != nil {
		t.Fatalf("the gateway refused the transaction up front, so the committer never saw it: %v", err)
	}
	t.Logf("submitted tx %s with one endorsement under a 2-of-2 policy", tx.Hash().Hex())

	// Wait for the committer's verdict to have been applied. Being still pending
	// is not a result: it means we never saw the verdict at all.
	stored, resolved := waitForResolvedTx(t, gw, tx.Hash(), 30*time.Second)
	if !resolved {
		t.Fatalf("inconclusive: tx %s was still pending after 30s, so the committer's verdict was "+
			"never observed and nothing can be concluded from this run", tx.Hash().Hex())
	}

	if stored == nil {
		t.Log("RESULT: the transaction resolved with no stored row, so eth_getTransactionByHash " +
			"answers null — the required behaviour. Note this is also what a transaction dropped " +
			"BEFORE submission looks like, so a [REJECTED] line in the log above is what confirms " +
			"the committer is the one that refused it")
	} else {
		// onlyApplied must have dropped it: a stored row means a receipt is
		// servable for a transaction that applied no state and spent no nonce.
		t.Errorf("REGRESSION: a row was stored for a transaction the ledger refused "+
			"(fabric status %s), so eth_getTransactionReceipt will serve a status-0 receipt "+
			"asserting a nonce that was never spent", stored.FabricTxStatus)
		raw, _ := json.Marshal(map[string]any{
			"ethStatus":      stored.Status,
			"fabricTxStatus": stored.FabricTxStatus.String(),
			"blockNumber":    stored.BlockNumber,
			"txIndex":        stored.TxIndex,
			"gasUsed":        stored.GasUsed,
		})
		t.Logf("RESULT: the gateway stored a row for the rejected transaction: %s", raw)

		if stored.FabricTxStatus.Valid() {
			t.Fatalf("the committer accepted a one-signature transaction under a 2-of-2 policy "+
				"(status %s) — the premise of this test is wrong and the namespace policy needs checking",
				stored.FabricTxStatus)
		}
		if stored.FabricTxStatus == blocks.StatusMVCCConflict {
			t.Fatalf("expected an endorsement/signature rejection, got an MVCC conflict — "+
				"something else wrote the same keys (status %s)", stored.FabricTxStatus)
		}
	}

	// The other half of the contract: the nonce is untouched, which is what makes
	// answering null correct rather than merely convenient.
	nonceAfter, err := gw.NonceAt(ctx, sender, nil)
	if err != nil {
		t.Fatalf("NonceAt after rejection: %v", err)
	}
	t.Logf("RESULT: sender nonce before = %d, after = %d", nonceBefore, nonceAfter)
	if nonceAfter != nonceBefore {
		t.Errorf("nonce moved from %d to %d; a rejected transaction must not consume a nonce",
			nonceBefore, nonceAfter)
	}

	// A resubmission at the same nonce must be accepted, since that is the only
	// recovery available to the client — and nothing in the RPC surface tells it so.
	resubmit, _, err := ethClient.txForDeploy(ctx, gw)
	if err != nil {
		t.Fatal(err)
	}
	if resubmit.Nonce() != tx.Nonce() {
		t.Errorf("resubmission nonce = %d, want %d (the rejected transaction's nonce is still free)",
			resubmit.Nonce(), tx.Nonce())
	}
}

// waitForResolvedTx waits until the gateway has stopped calling hash pending,
// which is the moment the committer's verdict has been applied, and returns the
// stored row if there is one.
//
// The distinction matters because TransactionByHash synthesises a transaction
// for anything still in flight, with BlockHash nil, BlockNumber 0 and no status
// fields -- so a non-nil result on its own means "still pending" just as often
// as it means "resolved", and the zero-valued FabricTxStatus of a pending
// placeholder prints as UNKNOWN, which reads deceptively like a committer
// verdict. BlockHash is the documented pending signal (see api.go), so it is the
// discriminator used here.
//
// A transaction still pending at the deadline is an inconclusive run, not a
// result, so the caller is expected to fail on it.
func waitForResolvedTx(
	t *testing.T, gw *core.Gateway, hash ethcommon.Hash, timeout time.Duration,
) (stored *domain.Transaction, resolved bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		got, err := gw.TransactionByHash(t.Context(), hash)
		switch {
		case err != nil:
			// Transient while the store is being written; keep waiting.
		case got == nil:
			// Nothing pending and nothing stored: resolved with no row.
			return nil, true
		case len(got.BlockHash) > 0:
			// Anchored in a block, so this is a real stored row.
			return got, true
		}
		time.Sleep(100 * time.Millisecond)
	}
	return nil, false
}
