package mediaanalysis

// SpeechAssessment records the evidence used to select an archive package for STT.
// Durations are measured on the selected audio track. A nil assessment on an
// inspection denotes an older inspection without an audio-content decision.
type SpeechAssessment struct {
	Decision          string        `json:"decision"`
	Reason            string        `json:"reason"`
	Method            string        `json:"method"`
	ModelSHA256       string        `json:"model_sha256,omitempty"`
	AnalyzedMillis    int64         `json:"analyzed_millis"`
	SpeechMillis      int64         `json:"speech_millis"`
	MusicMillis       int64         `json:"music_millis"`
	CrowdMillis       int64         `json:"crowd_millis"`
	StreamIndex       int           `json:"stream_index"`
	Windows           int           `json:"windows"`
	FirstSpeechMillis *int64        `json:"first_speech_millis,omitempty"`
	SpeechRanges      []SpeechRange `json:"speech_ranges,omitempty"`
}

type SpeechRange struct {
	StartMillis int64 `json:"start_millis"`
	EndMillis   int64 `json:"end_millis"`
}

const (
	SpeechTranscribe = "TRANSCRIBE"
	SpeechSkip       = "SKIP"
	SpeechReview     = "REVIEW"
)

func (s SpeechAssessment) valid(streams []AudioStream) bool {
	var previousEnd int64
	for _, interval := range s.SpeechRanges {
		if interval.StartMillis < previousEnd || interval.EndMillis <= interval.StartMillis || interval.EndMillis > s.AnalyzedMillis {
			return false
		}
		previousEnd = interval.EndMillis
	}
	if s.Method == "" || s.Reason == "" || s.Windows < 0 || s.AnalyzedMillis < 0 ||
		s.SpeechMillis < 0 || s.MusicMillis < 0 || s.CrowdMillis < 0 ||
		s.SpeechMillis > s.AnalyzedMillis || s.MusicMillis > s.AnalyzedMillis || s.CrowdMillis > s.AnalyzedMillis ||
		(s.ModelSHA256 != "" && !sha256Pattern.MatchString(s.ModelSHA256)) ||
		(s.FirstSpeechMillis != nil && (*s.FirstSpeechMillis < 0 || *s.FirstSpeechMillis >= s.AnalyzedMillis)) {
		return false
	}
	if s.Decision == SpeechReview {
		return true
	}
	if s.Decision != SpeechTranscribe && s.Decision != SpeechSkip {
		return false
	}
	if len(streams) == 0 {
		return s.Decision == SpeechSkip && s.AnalyzedMillis == 0 && s.Windows == 0
	}
	if s.Windows == 0 || s.AnalyzedMillis == 0 || s.ModelSHA256 == "" || (s.Decision == SpeechTranscribe && s.SpeechMillis == 0) {
		return false
	}
	for _, stream := range streams {
		if stream.Index == s.StreamIndex {
			return true
		}
	}
	return false
}
