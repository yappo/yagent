package orchestrator

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sync"

	"yagent/internal/domain"
)

const workflowCommitAttempts = 8

type workflowTransition func(domain.WorkflowSnapshot) (domain.WorkflowSnapshot, error)
type workflowCommandApplied func(domain.WorkflowSnapshot) bool

type workflowCoordinator struct {
	store domain.DurableWorkflowStore
	mu    sync.Mutex
	locks map[domain.WorkflowID]*workflowLockEntry
}

func newWorkflowCoordinator(store domain.DurableWorkflowStore) workflowCoordinator {
	return workflowCoordinator{store: store, locks: make(map[domain.WorkflowID]*workflowLockEntry)}
}

type workflowLockEntry struct {
	mu   sync.Mutex
	refs int
}

func (c *workflowCoordinator) create(ctx context.Context, snapshot domain.WorkflowSnapshot) (domain.WorkflowSnapshot, error) {
	if c.store == nil {
		return domain.WorkflowSnapshot{}, fmt.Errorf("durable workflow store is required")
	}
	if err := domain.ValidateWorkflowSnapshot(snapshot); err != nil {
		return domain.WorkflowSnapshot{}, err
	}
	unlock := c.lock(snapshot.Workflow.ID)
	defer unlock()

	err := c.store.CommitWorkflowSnapshot(ctx, 0, snapshot)
	if err == nil {
		return snapshot, nil
	}
	committed, loadErr := c.store.LoadWorkflowSnapshot(ctx, snapshot.Workflow.ID)
	if loadErr == nil && sameStoredSnapshot(committed, snapshot) {
		return committed, nil
	}
	if loadErr != nil && !errors.Is(loadErr, domain.ErrWorkflowNotFound) {
		return domain.WorkflowSnapshot{}, errors.Join(err, loadErr)
	}
	return domain.WorkflowSnapshot{}, err
}

// The file store serializes times and JSON payloads. Compare their persisted
// representation after an ambiguous commit, including every artifact and unit.
func sameStoredSnapshot(left, right domain.WorkflowSnapshot) bool {
	a, err := json.Marshal(left)
	if err != nil {
		return false
	}
	b, err := json.Marshal(right)
	return err == nil && bytes.Equal(a, b)
}

func (c *workflowCoordinator) update(ctx context.Context, workflowID domain.WorkflowID, transition workflowTransition, applied workflowCommandApplied) (domain.WorkflowSnapshot, error) {
	if c.store == nil {
		return domain.WorkflowSnapshot{}, fmt.Errorf("durable workflow store is required")
	}
	if transition == nil || applied == nil {
		return domain.WorkflowSnapshot{}, fmt.Errorf("workflow transition and applied predicate are required")
	}
	unlock := c.lock(workflowID)
	defer unlock()

	var lastConflict error
	for attempt := 0; attempt < workflowCommitAttempts; attempt++ {
		if err := ctx.Err(); err != nil {
			return domain.WorkflowSnapshot{}, err
		}
		current, err := c.store.LoadWorkflowSnapshot(ctx, workflowID)
		if err != nil {
			return domain.WorkflowSnapshot{}, err
		}
		if applied(current) {
			return current, nil
		}
		next, err := transition(current)
		if err != nil {
			return domain.WorkflowSnapshot{}, err
		}
		if !applied(next) {
			return domain.WorkflowSnapshot{}, fmt.Errorf("workflow command did not satisfy its applied predicate")
		}
		if err := domain.ValidateWorkflowSnapshot(next); err != nil {
			return domain.WorkflowSnapshot{}, err
		}
		err = c.store.CommitWorkflowSnapshot(ctx, current.Workflow.Revision, next)
		if err == nil {
			return next, nil
		}

		committed, loadErr := c.store.LoadWorkflowSnapshot(ctx, workflowID)
		if loadErr == nil && applied(committed) {
			return committed, nil
		}
		if loadErr != nil {
			return domain.WorkflowSnapshot{}, errors.Join(err, loadErr)
		}
		if errors.Is(err, domain.ErrWorkflowRevisionConflict) {
			lastConflict = err
			continue
		}
		return domain.WorkflowSnapshot{}, err
	}
	return domain.WorkflowSnapshot{}, fmt.Errorf("workflow %q commit did not converge after %d attempts: %w", workflowID, workflowCommitAttempts, lastConflict)
}

func (c *workflowCoordinator) lock(workflowID domain.WorkflowID) func() {
	c.mu.Lock()
	entry := c.locks[workflowID]
	if entry == nil {
		entry = &workflowLockEntry{}
		c.locks[workflowID] = entry
	}
	entry.refs++
	c.mu.Unlock()
	entry.mu.Lock()
	return func() {
		entry.mu.Unlock()
		c.mu.Lock()
		entry.refs--
		if entry.refs == 0 {
			delete(c.locks, workflowID)
		}
		c.mu.Unlock()
	}
}
