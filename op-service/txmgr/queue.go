package txmgr

import (
	"context"
	"errors"
	"math"
	"sync"

	"github.com/ethereum/go-ethereum/core/types"
	"golang.org/x/sync/errgroup"
)

type TxReceipt[T any] struct {
	// ID can be used to identify unique tx receipts within the receipt channel
	ID T
	// Receipt result from the transaction send
	Receipt *types.Receipt
	// Err contains any error that occurred during the tx send
	Err error
}

type Queue[T any] struct {
	ctx        context.Context
	txMgr      TxManager
	maxPending uint64
	groupLock  sync.Mutex
	groupCtx   context.Context
	group      *errgroup.Group
}

// NewQueue creates a new transaction sending Queue, with the following parameters:
//   - ctx: runtime context of the queue. If canceled, all ongoing send processes are canceled.
//   - txMgr: transaction manager to use for transaction sending
//   - maxPending: max number of pending txs at once (0 == no limit)
func NewQueue[T any](ctx context.Context, txMgr TxManager, maxPending uint64) *Queue[T] {
	if maxPending > math.MaxInt {
		// ensure we don't overflow as errgroup only accepts int; in reality this will never be an issue
		maxPending = math.MaxInt
	}
	return &Queue[T]{
		ctx:        ctx,
		txMgr:      txMgr,
		maxPending: maxPending,
	}
}

// Wait waits for all pending txs to complete (or fail).
func (q *Queue[T]) Wait() error {
	if q.group == nil {
		return nil
	}
	return q.group.Wait()
}

// handleResponse will wait for the response on the first passed channel,
// and then forward it on the second passed channel (attaching the id). It returns
// the response error or the context error if the context is canceled.
func handleResponse[T any](ctx context.Context, c chan SendResponse, d chan TxReceipt[T], id T) error {
	select {
	case response := <-c:
		d <- TxReceipt[T]{ID: id, Receipt: response.Receipt, Err: response.Err}
		return response.Err
	case <-ctx.Done():
		d <- TxReceipt[T]{ID: id, Err: ctx.Err()}
		return ctx.Err()
	}
}

// Send will wait until the number of pending txs is below the max pending,
// and then send the next tx asynchronously. The nonce of the transaction is
// determined synchronously, so transactions should be confirmed on chain in
// the order they are sent using this method.
//
// The actual tx sending is non-blocking, with the receipt returned on the
// provided receipt channel. If the channel is unbuffered, the goroutine is
// blocked from completing until the channel is read from.
func (q *Queue[T]) Send(id T, candidate TxCandidate, receiptCh chan TxReceipt[T]) {
	group, ctx := q.groupContext()
	responseChan := make(chan SendResponse, 1)
	handleResponse := func() error {
		return handleResponse(ctx, responseChan, receiptCh, id)
	}
	group.Go(handleResponse)                        // This blocks until the number of handlers is below the limit
	q.txMgr.SendAsync(ctx, candidate, responseChan) // Nonce management handled synchronously, i.e. before this returns
}

// SendPair sends an ordered pair of transactions — see TxManager.SendPairAsync
// for the pair contract — while holding a single maxPending slot for the whole
// pair, so pairs pipeline at the same depth as individual txs sent via Send.
//
// Exactly one receipt is forwarded on each receipt channel. Like Send, this
// blocks while the queue is at its maxPending limit, and a pair failure
// cancels the queue's shared error group.
func (q *Queue[T]) SendPair(firstID T, first TxCandidate, firstCh chan TxReceipt[T], secondID T, second TxCandidate, secondCh chan TxReceipt[T]) {
	q.sendPairInSlot(firstID, firstCh, secondID, secondCh, func(ctx context.Context, r1, r2 chan SendResponse) {
		q.txMgr.SendPairAsync(ctx, first, second, r1, r2) // nonces for both legs assigned synchronously, in order
	})
}

// SendSerialPair sends an ordered pair of transactions whose second leg is
// broadcast only after the first confirms — see TxManager.SendSerialPairAsync —
// while holding a single maxPending slot for the whole pair.
//
// Exactly one receipt is forwarded on each receipt channel. Like Send, this
// blocks while the queue is at its maxPending limit, and a pair failure
// cancels the queue's shared error group. Unlike SendPair, the caller must not
// queue another tx until both receipts have arrived, for the reason given on
// TxManager.SendSerialPairAsync.
func (q *Queue[T]) SendSerialPair(firstID T, first TxCandidate, firstCh chan TxReceipt[T], secondID T, second TxCandidate, secondCh chan TxReceipt[T]) {
	q.sendPairInSlot(firstID, firstCh, secondID, secondCh, func(ctx context.Context, r1, r2 chan SendResponse) {
		q.txMgr.SendSerialPairAsync(ctx, first, second, r1, r2) // nonces for both legs assigned synchronously, in order
	})
}

// sendPairInSlot takes one maxPending slot for a pair and forwards one receipt per
// leg; send hands the pair to the tx manager.
func (q *Queue[T]) sendPairInSlot(firstID T, firstCh chan TxReceipt[T], secondID T, secondCh chan TxReceipt[T], send func(ctx context.Context, r1, r2 chan SendResponse)) {
	group, ctx := q.groupContext()
	r1 := make(chan SendResponse, 1)
	r2 := make(chan SendResponse, 1)
	group.Go(func() error { // one slot for the whole pair
		err1 := handleResponse(ctx, r1, firstCh, firstID)
		err2 := handleResponse(ctx, r2, secondCh, secondID)
		return errors.Join(err1, err2)
	})
	send(ctx, r1, r2)
}

// TrySend sends the next tx, but only if the number of pending txs is below the
// max pending.
//
// Returns false if there is no room in the queue to send. Otherwise, the
// transaction is queued and this method returns true.
//
// The actual tx sending is non-blocking, with the receipt returned on the
// provided receipt channel. If the channel is unbuffered, the goroutine is
// blocked from completing until the channel is read from.
func (q *Queue[T]) TrySend(id T, candidate TxCandidate, receiptCh chan TxReceipt[T]) bool {
	group, ctx := q.groupContext()
	responseChan := make(chan SendResponse, 1)
	handler := func() error {
		return handleResponse(ctx, responseChan, receiptCh, id)
	}
	ok := group.TryGo(handler)
	if !ok {
		return false
	} else {
		q.txMgr.SendAsync(ctx, candidate, responseChan)
		return true
	}
}

// groupContext returns a Group and a Context to use when sending a tx.
//
// If any of the pending transactions returned an error, the queue's shared error Group is
// canceled. This method will wait on that Group for all pending transactions to return,
// and create a new Group with the queue's global context as its parent.
func (q *Queue[T]) groupContext() (*errgroup.Group, context.Context) {
	q.groupLock.Lock()
	defer q.groupLock.Unlock()
	if q.groupCtx == nil || q.groupCtx.Err() != nil {
		// no group exists, or the existing context has an error, so we need to wait
		// for existing group threads to complete (if any) and create a new group
		if q.group != nil {
			_ = q.group.Wait()
		}
		q.group, q.groupCtx = errgroup.WithContext(q.ctx)
		if q.maxPending > 0 {
			q.group.SetLimit(int(q.maxPending))
		}
	}
	return q.group, q.groupCtx
}
