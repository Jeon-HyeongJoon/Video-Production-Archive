package sqliteevidence

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"slices"

	"videoarchive/internal/application/capability"
)

// A recovery can fail before an empty destination database may be created.
// Its observation ledger therefore lives beside the configured Control DB.
func RecoveryLedgerPath(controlDB string) string { return controlDB + ".recovery-evidence.db" }

type ControlReader struct {
	Primary   *Store
	ControlDB string
}

func (r ControlReader) recoveryStore() (*Store, error) {
	path := RecoveryLedgerPath(r.ControlDB)
	if _, err := os.Stat(path); errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	} else if err != nil {
		return nil, err
	}
	return Open(path)
}

func (r ControlReader) ByRun(ctx context.Context, id string) ([]capability.Evidence, error) {
	rows, err := r.Primary.ByRun(ctx, id)
	if err != nil || len(rows) > 0 {
		return rows, err
	}
	secondary, err := r.recoveryStore()
	if err != nil || secondary == nil {
		return nil, err
	}
	defer secondary.Close()
	return secondary.ByRun(ctx, id)
}

func (r ControlReader) RecentCapabilityRuns(ctx context.Context) ([]capability.Evidence, error) {
	return r.ByTarget(ctx, "")
}
func (r ControlReader) ByTarget(ctx context.Context, target string) ([]capability.Evidence, error) {
	rows, err := r.Primary.ByTarget(ctx, target)
	if err != nil {
		return nil, err
	}
	secondary, err := r.recoveryStore()
	if err != nil || secondary == nil {
		return rows, err
	}
	defer secondary.Close()
	more, err := secondary.ByTarget(ctx, target)
	if err != nil {
		return nil, err
	}
	rows = append(rows, more...)
	slices.SortStableFunc(rows, func(a, b capability.Evidence) int {
		return b.ObservedAt.Compare(a.ObservedAt)
	})
	return rows[:min(50, len(rows))], nil
}
