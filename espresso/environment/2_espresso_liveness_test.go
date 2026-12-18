package environment_test

import (
	"context"
	"math/big"
	"math/rand"
	"testing"

	env "github.com/ethereum-optimism/optimism/espresso/environment"
	optypes "github.com/ethereum-optimism/optimism/op-core/types"
	"github.com/ethereum-optimism/optimism/op-e2e/e2eutils/wait"
	"github.com/ethereum-optimism/optimism/op-e2e/system/e2esys"
	"github.com/ethereum-optimism/optimism/op-e2e/system/helpers"
)

// TestE2eDevnetWithEspressoDegradedLiveness is a test that checks that
// the rollup will continue to make progress even in the event of intermittent
// Espresso system failures.
//
// The Criteria for this test is as follows:
//
//	Requirement: Resubmission to Espresso.
//		Randomly turn the Espresso builder off and on. Check that the rollup
//		continues to make progress, including progressing settlement on the
//		base layer.
//
// We don't have any direct way of turning the Espresso builder off and on via
// the Dev node API at the moment.  However, we do have the ability to turn
// the consensus layer on and off via turning hotshot on and off.
//
// This is **NOT** the same thing, nor would it result in the same behavior as
// turning the Builder off and on. For the following reasons:
//
//	1 HotShot being off means no new blocks are being produced
//	2 The Builder being off means that only empty blocks are being produced
//	3 Turning the Builder off potentially means losing pool information,
//	  requiring re-submission so that the builder can include the transaction
//	  in the next block.
//
// With these caveats in mind, we may be able to simulate the behavior of 2
// at the very least, if we intercept the client submitting transactions to
// Espresso, and simulating the client being unable to submit transactions.
// Likewise, we might be able to simulate 3 by falsely reporting to the
// submitter that the transaction was submitted successfully, and withholding
// the submission itself.
func TestE2eDevnetWithEspressoDegradedLiveness(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	launcher := new(env.EspressoDevNodeLauncherDocker)

	// Intercept the batcher's submissions to Espresso
	intercept, option := env.SetupQueryServiceIntercept(
		// This decider rolls a number 0-9 per submission. On 0 (~10%) it
		// reports a successful submission to Espresso without actually
		// submitting it; on 1 (~10%) it fails the submission as if the
		// service were unavailable. Otherwise the submission goes through.
		env.SetDecider(env.NewRandomRollFakeSubmitTransactionSuccess(
			10,
			0,
			1,
			rand.New(rand.NewSource(0)),
		)),
	)

	system, espressoDevNode, err := launcher.StartE2eDevnet(ctx, t, option)

	// Signal the testnet to shut down
	if have, want := err, error(nil); have != want {
		t.Fatalf("failed to start dev environment with espresso dev node:\nhave:\n\t\"%v\"\nwant:\n\t\"%v\"\n", have, want)
	}

	defer system.Close()
	defer func() {
		err = espressoDevNode.Stop()
		if err != nil {
			t.Fatalf("failed to stop espresso dev node: %v", err)
		}
	}()

	addressAlice := system.Cfg.Secrets.Addresses().Alice

	l2Seq := system.NodeSourceClient(e2esys.RoleSeq)
	l2Verif := system.NodeClient(e2esys.RoleVerif)

	balanceAliceInitial, err := l2Verif.BalanceAt(ctx, addressAlice, nil)
	if have, want := err, error(nil); have != want {
		t.Fatalf("Failed to fetch Alice's balance:\nhave:\n\t\"%v\"\nwant:\n\t\"%v\"\n", have, want)
	}

	const N = 10
	{
		var receipts []*optypes.Receipt

		for i := range N {
			receipt := helpers.SendL2TxWithID(t, system.Cfg.L2ChainIDBig(), l2Seq, system.Cfg.Secrets.Bob, func(opts *helpers.TxOpts) {
				opts.Nonce = uint64(i)
				opts.ToAddr = &addressAlice
				opts.Value = big.NewInt(1)
			})

			receipts = append(receipts, receipt)
		}

		// Let's verify that all of our transactions came through successfully
		for _, receipt := range receipts {
			_, err := wait.ForReceiptOK(ctx, l2Verif, receipt.TxHash)
			if have, want := err, error(nil); have != want {
				t.Fatalf("Waiting for L2 tx on verification client:\nhave:\n\t\"%v\"\nwant:\n\t\"%v\"\n", have, want)
			}
		}

		// Alice's balance should have increased by N
		balanceAliceFinal, err := l2Verif.BalanceAt(ctx, addressAlice, nil)
		if have, want := err, error(nil); have != want {
			t.Fatalf("Failed to fetch Alice's balance:\nhave:\n\t\"%v\"\nwant:\n\t\"%v\"\n", have, want)
		}

		expectedBalance := new(big.Int).Add(balanceAliceInitial, big.NewInt(int64(N)))
		if balanceAliceFinal.Cmp(expectedBalance) != 0 {
			t.Fatalf("Alice's balance did not increase as expected:\nhave:\n\t\"%v\"\nwant:\n\t\"%v\"\n", balanceAliceFinal, expectedBalance)
		}
	}

	// Make sure the degraded liveness was actually exercised.
	t.Logf("espresso intercept: dropped=%d unavailable=%d recovered=%d",
		intercept.Dropped(), intercept.Unavailable(), intercept.Recovered())
	if intercept.Unavailable() == 0 {
		t.Fatalf("no Espresso submission failed as unavailable; the test did not exercise resubmission after errors")
	}
	// A dropped submission is reported as successful, so only a later
	// successful resubmission of the same payload shows the batcher recovered.
	if intercept.Recovered() == 0 {
		t.Fatalf("no dropped Espresso submission was resubmitted successfully (dropped=%d)", intercept.Dropped())
	}
}
