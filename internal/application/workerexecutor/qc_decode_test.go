package workerexecutor

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"path/filepath"
	"slices"
	"strconv"
	"testing"
	"time"

	"videoarchive/internal/core/execution"
	"videoarchive/internal/core/qc"
	"videoarchive/internal/core/workflow"
)

// Requirement: QCT-006
func TestRenditionQCRequiresFullStreamDecode(t *testing.T) {
	for _, sample := range []struct{ name, damagedStream string }{
		{"healthy", ""}, {"damaged video", "v:0"}, {"damaged second audio", "a:1"},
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
			start := time.Now()
			result := registry.ExecuteDirect(context.Background(), spec, 1)
			t.Logf("bytes=%d sha256=%s QC=%s success=%t", size, sum, time.Since(start), result.Success)
			if sample.damagedStream != "" {
				if result.Success || result.QCFailure == nil || result.ProcessExitCode == nil || *result.ProcessExitCode == 0 || result.CauseCode != "QC_CHECK_FAILED" || len(result.QCFailure.Checks) != 1 || result.QCFailure.Checks[0].Kind != qc.CheckDecodable || result.QCFailure.Checks[0].Actual != "INVALID_MEDIA_DATA" {
					t.Fatalf("damaged packet QC=%+v", result)
				}
				if exists, err := roots.MustRoot("archive").Exists(spec.Outputs[0].RelativePath); err != nil || exists {
					t.Fatal("failed QC report published", exists, err)
				}
			} else {
				if !result.Success || !slices.Contains(result.VerificationReferences, "verification://full-av-decode/"+spec.Outputs[0].ID+"/"+sum) {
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
			} else if result.FailureClass != workflow.FailureTransient || result.CauseCode != "QC_DECODE_EXECUTION_FAILED" || (mode == "decoder process error" && result.ProcessExitCode == nil) {
				t.Fatal(result)
			}
			if exists, err := roots.MustRoot("archive").Exists(spec.Outputs[0].RelativePath); err != nil || exists {
				t.Fatal("incomplete decode published QC", exists, err)
			}
		})
	}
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
