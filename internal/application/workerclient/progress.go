package workerclient

import (
	"context"
	"fmt"
	"sync"
	"time"

	"videoarchive/internal/core/execution"
)

type observation struct {
	sequence uint64
	update   execution.ProgressUpdate
	batch    *inspectionBatch
}

// Small inspections fit in the ordered transport queue, including all three
// boundaries per original. For larger runs, keep the first original's trace
// and then at most one pending cumulative snapshot while HTTP is in flight.
const detailedInspectionLimit = 8

type inspectionBatch struct {
	latest execution.ProgressUpdate
	due    time.Time
	flush  chan struct{}
}

// Progress delivery owns a small ordered queue per attempt. Lease renewal and
// subprocess pipes can continue even when Control stops accepting telemetry.
type progressDelivery struct {
	mu         sync.Mutex
	produced   uint64
	pending    chan observation
	done       chan struct{}
	stop       context.CancelFunc
	inspection bool
	batch      *inspectionBatch
	sawSpeech  bool
}

func (client *Client) newProgressDelivery(ctx context.Context, assignment Assignment, reportError func(error)) *progressDelivery {
	ctx, cancel := context.WithCancel(ctx)
	d := &progressDelivery{
		pending: make(chan observation, 32), done: make(chan struct{}), stop: cancel,
		inspection: assignment.ExecutionSpec.Operation == execution.OperationInspectMedia,
	}
	go func() {
		defer close(d.done)
		for {
			select {
			case <-ctx.Done():
				return
			case sample, ok := <-d.pending:
				if !ok || ctx.Err() != nil {
					return
				}
				if b := sample.batch; b != nil {
					select {
					case <-ctx.Done():
						return
					case <-b.flush:
					case <-time.After(time.Until(b.due)):
					}
					d.mu.Lock()
					sample.update = b.latest
					if d.batch == b {
						d.batch = nil
					}
					d.mu.Unlock()
				}
				if err := client.reportProgress(ctx, assignment, sample.sequence, sample.update); err != nil && ctx.Err() == nil {
					reportError(fmt.Errorf("Job %s Step %s token %d progress %d: %w", assignment.JobID, assignment.StepID, assignment.FencingToken, sample.sequence, err))
				}
			}
		}
	}()
	return d
}

func (d *progressDelivery) observe(_ context.Context, update execution.ProgressUpdate) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	update.WorkerObservedAt = time.Now().UTC()
	sample := observation{update: update}
	firstSpeech := update.InspectionPhase == execution.InspectionSpeechAssessment && !d.sawSpeech
	if firstSpeech {
		d.sawSpeech = true
	}
	if update.Status == execution.ProgressInspecting && update.InputCount > detailedInspectionLimit && update.InputIndex > 1 {
		final := update.InspectionPhase == execution.InspectionFileComplete && update.InputIndex == update.InputCount
		if d.batch != nil {
			d.batch.latest = update
			if final || firstSpeech {
				d.flushInspection()
			}
			return nil
		}
		if !final && !firstSpeech {
			d.batch = &inspectionBatch{latest: update, due: update.WorkerObservedAt.Add(time.Second), flush: make(chan struct{})}
			sample.batch = d.batch
		}
	}
	d.produced++
	sample.sequence = d.produced
	select {
	case d.pending <- sample:
	default: // The sequence gap is detectable at the next sample or settlement.
		if sample.batch != nil {
			d.batch = nil
		}
	}
	return nil
}

// Caller holds mu. End the sampling interval before the result is reported.
func (d *progressDelivery) flushInspection() {
	if d.batch != nil {
		close(d.batch.flush)
		d.batch = nil
	}
}

func (d *progressDelivery) finish() uint64 {
	d.mu.Lock()
	d.flushInspection()
	close(d.pending) // The executor has returned and all process readers have joined.
	d.mu.Unlock()
	if d.inspection {
		// The inspection backlog is bounded and each HTTP request has a retry
		// deadline. Let its final counts reach Control before settlement.
		<-d.done
		d.stop()
		return d.produced
	}
	timer := time.NewTimer(2 * time.Second)
	defer timer.Stop()
	select {
	case <-d.done:
	case <-timer.C:
		d.stop()
		<-d.done
	}
	d.stop()
	return d.produced
}
