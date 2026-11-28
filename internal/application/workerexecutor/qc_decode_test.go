package workerexecutor

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"videoarchive/internal/core/execution"
	"videoarchive/internal/core/qc"
	"videoarchive/internal/core/workflow"
)

// Requirement: QCT-006
func TestRenditionQCRequiresFullStreamDecode(t *testing.T) {
	for _, sample := range []struct{ name, damagedStream, diagnostic string }{
		{"healthy", "", ""},
		{"damaged video", "v:0", "Invalid NAL unit size ("},
		{"damaged second audio", "a:1", "Error decoding AAC frame header."},
	} {
		t.Run(sample.name, func(t *testing.T) {
			config, roots, spec := mediaVerificationFixture(t, 3000)
			input := spec.Inputs[0]
			root := roots.MustRoot(input.StorageID)
			file, err := root.ExternalProcessPath(input.RelativePath)
			renderTestOK(t, err)
			args := []string{"-v", "error", "-y", "-f", "lavfi", "-i", "testsrc2=s=160x90:r=24:d=3"}
			if sample.damagedStream == "a:1" {
				args = append(args, "-f", "lavfi", "-i", "sine=d=3", "-map", "0:v", "-map", "1:a", "-map", "1:a", "-c:a", "aac")
				input.HasAudio = true
			} else {
				args = append(args, "-an")
			}
			mediaCommand(t, config.Tools.FFmpeg.Executable, append(args, "-c:v", "libx264", "-threads", "1", "-movflags", "+faststart", file)...)
			if sample.damagedStream != "" {
				var list struct{ Packets []struct{ Pos, Size string } }
				renderTestOK(t, json.Unmarshal(mediaCommand(t, config.Tools.FFprobe.Executable, "-v", "error", "-select_streams", sample.damagedStream, "-show_packets", "-show_entries", "packet=pos,size", "-of", "json", file), &list))
				if len(list.Packets) < 8 {
					t.Fatal(len(list.Packets))
				}
				packet := list.Packets[len(list.Packets)/2]
				at, err := strconv.Atoi(packet.Pos)
				renderTestOK(t, err)
				data, err := root.ReadFile(input.RelativePath)
				renderTestOK(t, err)
				if sample.damagedStream == "a:1" {
					n, err := strconv.Atoi(packet.Size)
					renderTestOK(t, err)
					copy(data[at:at+n], bytes.Repeat([]byte{0xff}, n))
				} else {
					copy(data[at:at+4], []byte{0x7f, 0xff, 0xff, 0xff})
				}
				renderTestOK(t, root.WriteFile(input.RelativePath, data, 0600))
			}
			size, sum, err := root.FileSHA256(input.RelativePath)
			renderTestOK(t, err)
			input.Checksum = sum
			input.VideoDurationMillis = 3000
			input.Width = 160
			input.Height = 90
			spec.Inputs = []execution.InputReference{input}
			spec.Parameters.SourceInputs = spec.Inputs
			spec.Outputs = spec.Outputs[:1]
			spec, err = execution.NewStepExecutionSpec(spec)
			renderTestOK(t, err)
			registry, err := NewProduction(config, roots)
			renderTestOK(t, err)
			ops := registry.handlers[execution.OperationInspectMedia].(*inspectionOperationHandler).operations
			decode := &observedQCDecode{StreamRunner: ops.runner}
			ops.runner = decode
			start := time.Now()
			result := registry.ExecuteDirect(context.Background(), spec, 1)
			if decode.calls != 1 {
				t.Fatalf("expected one real decode, observed %d", decode.calls)
			}
			exitCode := 0
			if decode.err != nil {
				var exit *exec.ExitError
				if !errors.As(decode.err, &exit) {
					t.Fatalf("decoder did not return an exit status: %v", decode.err)
				}
				exitCode = exit.ExitCode()
			}
			t.Logf("bytes=%d sha256=%s QC=%s ffmpeg_exit=%d success=%t", size, sum, time.Since(start), exitCode, result.Success)
			if sample.damagedStream != "" {
				if !strings.Contains(decode.stderr.String(), sample.diagnostic) {
					t.Fatalf("decoder did not report %q for %s: %s", sample.diagnostic, sample.damagedStream, &decode.stderr)
				}
				if result.Success || result.FailureClass != workflow.FailureInput || result.CauseCode != "QC_CHECK_FAILED" || result.ProcessExitCode == nil || *result.ProcessExitCode != exitCode || len(result.Outputs) != 0 || len(result.VerificationReferences) != 0 {
					detail, _ := json.Marshal(result)
					t.Fatalf("expected measured QC failure with FFmpeg exit %d, got %s", exitCode, detail)
				}
				failure := result.QCFailure
				wantCheck := qc.Check{Kind: qc.CheckDecodable, Expected: "FULL_AV_DECODE_COMPLETED", Actual: "INVALID_MEDIA_DATA"}
				if failure == nil || failure.AssessmentID != spec.Outputs[0].ID || failure.TargetArtifactID != input.OriginalAssetID || failure.SourceInspectionID != input.InspectionID || !slices.Equal(failure.Checks, []qc.Check{wantCheck}) {
					detail, _ := json.Marshal(failure)
					t.Fatalf("incorrect damage evidence: %s", detail)
				}
				if exists, err := roots.MustRoot("archive").Exists(spec.Outputs[0].RelativePath); err != nil || exists {
					t.Fatal("failed QC report published", exists, err)
				}
			} else {
				if exitCode != 0 || !result.Success || !slices.Contains(result.VerificationReferences, "verification://full-av-decode/"+spec.Outputs[0].ID+"/"+sum) {
					t.Fatalf("clean packet QC=%+v", result)
				}
				data, err := roots.MustRoot("archive").ReadFile(spec.Outputs[0].RelativePath)
				renderTestOK(t, err)
				var report qc.QCAssessment
				renderTestOK(t, json.Unmarshal(data, &report))
				if !slices.Contains(report.Checks, qc.Check{Kind: qc.CheckDecodable, Passed: true, Expected: "FULL_AV_DECODE_COMPLETED", Actual: "FULL_AV_DECODE_COMPLETED"}) {
					t.Fatal(report.Checks)
				}
			}
		})
	}
	for _, mode := range []string{"cancelled decode", "missing decoder", "decoder process error"} {
		t.Run(mode, func(t *testing.T) {
			config, roots, spec := mediaVerificationFixture(t, 1000)
			switch mode {
			case "missing decoder":
				config.Tools.FFmpeg.Executable = filepath.Join(t.TempDir(), "missing")
			case "decoder process error":
				config.Tools.FFmpeg.Executable = config.Tools.FFprobe.Executable
			}
			registry, err := NewProduction(config, roots)
			renderTestOK(t, err)
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			if mode == "cancelled decode" {
				ops := registry.handlers[execution.OperationInspectMedia].(*inspectionOperationHandler).operations
				ops.runner = cancelDecodeProgress{ops.runner, cancel}
			}
			result := registry.ExecuteDirect(ctx, spec, 1)
			if result.Success || result.QCFailure != nil || len(result.Outputs) != 0 {
				t.Fatal(result)
			}
			if mode == "cancelled decode" {
				if result.Cancellation == nil || !result.Cancellation.ProcessStopped || !result.Cancellation.CleanupConfirmed {
					t.Fatal(result)
				}
			} else {
				if result.FailureClass != workflow.FailureTransient || result.CauseCode != "QC_DECODE_EXECUTION_FAILED" {
					t.Fatal(result)
				}
				if mode == "missing decoder" && result.ProcessExitCode != nil {
					t.Fatalf("missing decoder reported exit %d", *result.ProcessExitCode)
				}
				if mode == "decoder process error" && (result.ProcessExitCode == nil || *result.ProcessExitCode == 0) {
					t.Fatal("decoder process failure requires its nonzero exit status", result)
				}
			}
			if exists, err := roots.MustRoot("archive").Exists(spec.Outputs[0].RelativePath); err != nil || exists {
				t.Fatal("incomplete decode published QC", exists, err)
			}
		})
	}
}

type observedQCDecode struct {
	execution.StreamRunner
	calls  int
	err    error
	stderr bytes.Buffer
}

func (r *observedQCDecode) RunStreams(ctx context.Context, exe string, args []string, stdout, stderr io.Writer) error {
	r.calls++
	r.err = r.StreamRunner.RunStreams(ctx, exe, args, stdout, io.MultiWriter(stderr, &r.stderr))
	return r.err
}

// Cancel after the real decoder emits its first progress bytes. The process
// still runs under CommandContext and the registry owns cancellation cleanup.
type cancelDecodeProgress struct {
	execution.StreamRunner
	cancel context.CancelFunc
}

func (r cancelDecodeProgress) RunStreams(ctx context.Context, exe string, args []string, stdout, stderr io.Writer) error {
	return r.StreamRunner.RunStreams(ctx, exe, args, io.MultiWriter(stdout, r), stderr)
}

func (r cancelDecodeProgress) Write(p []byte) (int, error) {
	r.cancel()
	return len(p), nil
}
