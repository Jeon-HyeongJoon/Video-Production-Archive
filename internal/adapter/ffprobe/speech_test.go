package ffprobe

import (
	"context"
	"strings"
	"testing"

	"videoarchive/internal/core/mediaanalysis"
)

// Requirement: SPH-004
func TestIntakeDistinguishesAbsentAudioFromUnavailableSpeechAnalysis(t *testing.T) {
	t.Setenv("ARCHIVE_SPEECH_MODEL", "")
	for _, test := range []struct {
		name, audio, decision, reason string
	}{
		{"no audio", "", mediaanalysis.SpeechSkip, "NO_AUDIO_STREAM"},
		{"audio with no model", `,{"index":1,"codec_type":"audio","codec_name":"aac","sample_rate":"48000","channels":2}`, mediaanalysis.SpeechReview, "MISSING_MODEL_OR_INPUT"},
	} {
		t.Run(test.name, func(t *testing.T) {
			payload := `{"format":{"format_name":"mov","duration":"6","size":"1024"},"streams":[{"index":0,"codec_type":"video","codec_name":"h264","width":320,"height":180,"avg_frame_rate":"25/1","r_frame_rate":"25/1"}` + test.audio + `]}`
			inspector, err := NewInspector("ffprobe", "fixture", "worker", fixedProbeRunner{payload: []byte(payload)})
			if err != nil {
				t.Fatal(err)
			}
			request := Request{InspectionID: "inspection", OriginalAssetID: "original", OriginalChecksum: strings.Repeat("a", 64), ResolvedInputPath: "input.mov"}
			inspection, err := inspector.InspectForOrganization(context.Background(), request, "")
			if err != nil {
				t.Fatal(err)
			}
			result := inspection.SpeechAssessment
			if result == nil || result.Decision != test.decision || result.Reason != test.reason || result.Windows != 0 ||
				inspection.OriginalChecksum != request.OriginalChecksum || inspection.OriginalAssetID != request.OriginalAssetID {
				t.Fatalf("expected %s with traceable evidence, got %+v", test.decision, inspection)
			}
		})
	}
}
