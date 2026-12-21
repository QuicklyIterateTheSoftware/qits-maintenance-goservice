package store

import (
	"context"
	"errors"

	"github.com/jackc/pgx/v5"
)

// beginner is a handle a transaction can be opened on: a pool, a connection,
// or a transaction (where Begin opens a savepoint).
type beginner interface {
	Begin(ctx context.Context) (pgx.Tx, error)
}

// ErrNoTransactions says the Queries were built on a handle that cannot open
// a transaction, so writes that must land together cannot be made.
var ErrNoTransactions = errors.New("the store's handle cannot open a transaction")

// InTx runs fn with Queries bound to one transaction, and commits it when fn
// returns nil. An error from fn, or a failed commit, rolls every write back.
func (q *Queries) InTx(ctx context.Context, fn func(*Queries) error) error {
	b, ok := q.db.(beginner)
	if !ok {
		return ErrNoTransactions
	}
	tx, err := b.Begin(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(context.WithoutCancel(ctx)) }()
	if err := fn(q.WithTx(tx)); err != nil {
		return err
	}
	return tx.Commit(ctx)
}
