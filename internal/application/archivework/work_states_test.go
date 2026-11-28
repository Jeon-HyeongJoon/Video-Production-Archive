package archivework

import (
	"testing"

	"videoarchive/internal/application/archiveintakeworkspace"
	"videoarchive/internal/application/archiveworkspace"
	"videoarchive/internal/core/archiverun"
	"videoarchive/internal/core/vocabulary"
	"videoarchive/internal/core/workflow"
)

// Requirement: DSH-061
func TestWorkLifecycleUsesObservedWaitPauseAndIntervention(t *testing.T) {
	drive := archiveintakeworkspace.DriveView{ArchiveRunState: "STAGE_ONE_RUNNING"}
	child := func(id string, step workflow.StepState, reason vocabulary.WaitReason) ChildJob {
		return ChildJob{Folder: id, Role: ChildFolder, Job: archiveworkspace.JobSummary{JobID: id, StepState: step, WaitReason: reason}}
	}
	memory := child("mem", workflow.Waiting, vocabulary.WaitMemory)
	slot := child("slot", workflow.Waiting, vocabulary.WaitSlot)
	input := child("input", workflow.Waiting, vocabulary.WaitInput)
	paused := child("paused", workflow.Paused, "")
	running := child("running", workflow.Running, "")
	for _, tc := range []struct {
		name   string
		jobs   []ChildJob
		state  State
		reason vocabulary.WaitReason
	}{
		{"memory", []ChildJob{memory}, StateWaitingResource, vocabulary.WaitMemory},
		{"slot", []ChildJob{slot}, StateWaitingResource, vocabulary.WaitSlot},
		{"multiple wait reasons", []ChildJob{slot, memory}, StateWaitingResource, ""},
		{"pause", []ChildJob{paused}, StatePaused, ""},
		{"queued", []ChildJob{child("queued", workflow.Queued, "")}, StateQueued, ""},
		{"active sibling", []ChildJob{memory, running}, StateActive, ""},
		{"input", []ChildJob{input, running}, StateAttention, vocabulary.WaitInput},
		{"failure", []ChildJob{input, child("failed", workflow.Failed, "")}, StateFailed, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			current := summarizeRun(archiverun.State{ID: "run"}, tc.jobs, drive, true, nil)
			readback := summarizeProjectedRun("run", drive, nil, tc.jobs, nil)
			want := []Summary{current, readback}
			if len(tc.jobs) == 1 {
				want = append(want, StandaloneSummary(tc.jobs[0].Job))
			}
			for _, s := range want {
				if s.State != tc.state || s.WaitReason != tc.reason {
					t.Fatalf("got %s %s, want %s %s", s.State, s.WaitReason, tc.state, tc.reason)
				}
			}
		})
	}
}
