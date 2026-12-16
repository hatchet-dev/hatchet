package repository

import (
	"context"

	"github.com/google/uuid"

	"github.com/hatchet-dev/hatchet/pkg/repository/sqlchelpers"
	"github.com/hatchet-dev/hatchet/pkg/repository/sqlcv1"
)

type OptimisticTx struct {
	tx           sqlcv1.DBTX
	commit       func(ctx context.Context) error
	rollback     func()
	postCommit   []func()
	postRollback []func()
	committed    bool
}

func (s *sharedRepository) PrepareOptimisticTx(ctx context.Context, tenantId uuid.UUID) (*OptimisticTx, error) {
	tx, commit, rollback, err := sqlchelpers.PrepareTx(ctx, s.pool.ForTenant(tenantId), s.l)

	if err != nil {
		return nil, err
	}

	return &OptimisticTx{
		tx:         tx,
		commit:     commit,
		rollback:   rollback,
		postCommit: make([]func(), 0),
	}, nil
}

func (o *OptimisticTx) AddPostCommit(f func()) {
	o.postCommit = append(o.postCommit, f)
}

// AddPostRollback registers f to run if the transaction is rolled back instead of committed.
func (o *OptimisticTx) AddPostRollback(f func()) {
	o.postRollback = append(o.postRollback, f)
}

func (o *OptimisticTx) Commit(ctx context.Context) error {
	err := o.commit(ctx)

	if err != nil {
		return err
	}

	o.committed = true

	for _, f := range o.postCommit {
		doCallback(f)
	}

	return err
}

func (o *OptimisticTx) Rollback() {
	o.rollback()

	if o.committed {
		return
	}

	for _, f := range o.postRollback {
		f()
	}

	o.postRollback = nil
}

func doCallback(f func()) {
	go func() {
		defer func() {
			recover() // nolint: errcheck
		}()

		f()
	}()
}
