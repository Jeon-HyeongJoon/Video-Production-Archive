package transcription

import (
	"errors"
	"strings"
	"unicode"
)

var ErrInvalidQualityAssessment = errors.New("transcript quality assessment is incomplete or invalid")

const QualityPolicyReference = "transcript-quality@v2"
const encodingQualityPolicyReference = "transcript-quality@v3"
const maxReviewPositions = 8

const (
	qualityMaximumSegmentMillis       int64 = 15_000
	qualityMinimumDurationMillis      int64 = 5_000
	qualityMinimumCharactersPerSecond int64 = 1
)

type QualityState string

const (
	QualityPassed            QualityState = "PASSED"
	QualityReviewRecommended QualityState = "REVIEW_RECOMMENDED"
)

func (state QualityState) Valid() bool {
	return state == QualityPassed || state == QualityReviewRecommended
}

type QualityReason string

const (
	QualityReasonUndecodableText  QualityReason = "UNDECODABLE_TEXT"
	QualityReasonUnresolvedTiming QualityReason = "UNRESOLVED_TIMING"
	QualityReasonRepeatedText     QualityReason = "REPEATED_SEGMENT_TEXT"
	QualityReasonSegmentTooLong   QualityReason = "SEGMENT_TOO_LONG"
	QualityReasonLowTextDensity   QualityReason = "LOW_TEXT_DENSITY"
)

func (reason QualityReason) Valid() bool {
	return reason == QualityReasonSegmentTooLong || reason == QualityReasonLowTextDensity || reason == QualityReasonUnresolvedTiming || reason == QualityReasonRepeatedText || reason == QualityReasonUndecodableText
}

// QualityAssessment is a deterministic signal that a published Transcript
// should be checked by a person. It is not a ContentReview and does not change
// successful STT workflow completion.
type QualityAssessment struct {
	UndecodableTextCount       int             `json:"undecodable_text_count,omitempty"`
	UndecodablePositionsMillis []int64         `json:"undecodable_positions_millis,omitempty"`
	UnresolvedTimingCount      int             `json:"unresolved_timing_count,omitempty"`
	UnresolvedPositionsMillis  []int64         `json:"unresolved_positions_millis,omitempty"`
	RepeatedRunCount           int             `json:"repeated_run_count,omitempty"`
	RepeatedPositionsMillis    []int64         `json:"repeated_positions_millis,omitempty"`
	IssueCount                 int             `json:"issue_count,omitempty"`
	PolicyReference            string          `json:"policy_reference"`
	State                      QualityState    `json:"state"`
	Reasons                    []QualityReason `json:"reasons"`
	DurationMillis             int64           `json:"duration_millis"`
	SegmentCount               int             `json:"segment_count"`
	TextCharacterCount         int             `json:"text_character_count"`
}

func AssessQuality(source Content) (QualityAssessment, error) {
	content, err := source.Normalize()
	if err != nil {
		return QualityAssessment{}, ErrInvalidQualityAssessment
	}
	assessment := QualityAssessment{
		PolicyReference:       QualityPolicyReference,
		State:                 QualityPassed,
		UnresolvedTimingCount: len(content.UnresolvedTiming),
		SegmentCount:          len(content.Segments),
	}
	if len(content.UndecodableText) > 0 {
		assessment.PolicyReference = encodingQualityPolicyReference
		assessment.UndecodableTextCount = len(content.UndecodableText)
		assessment.IssueCount += assessment.UndecodableTextCount
		assessment.Reasons = append(assessment.Reasons, QualityReasonUndecodableText)
		for i, cue := range content.UndecodableText {
			assessment.DurationMillis = max(assessment.DurationMillis, cue.EndMillis)
			if i < maxReviewPositions {
				assessment.UndecodablePositionsMillis = append(assessment.UndecodablePositionsMillis, cue.StartMillis)
			}
		}
	}
	if len(content.UnresolvedTiming) > 0 {
		assessment.IssueCount += len(content.UnresolvedTiming)
		assessment.Reasons = append(assessment.Reasons, QualityReasonUnresolvedTiming)
		for i, point := range content.UnresolvedTiming {
			assessment.DurationMillis = max(assessment.DurationMillis, point.AtMillis)
			if i < maxReviewPositions {
				assessment.UnresolvedPositionsMillis = append(assessment.UnresolvedPositionsMillis, point.AtMillis)
			}
		}
	}
	segmentTooLong := false
	var previousText string
	var runStart int64
	var consecutive int
	for _, segment := range content.Segments {
		assessment.DurationMillis = max(assessment.DurationMillis, segment.EndMillis)
		// Ignore whitespace and punctuation differences between adjacent captions.
		text := strings.Map(func(r rune) rune {
			if unicode.IsLetter(r) || unicode.IsDigit(r) {
				return unicode.ToLower(r)
			}
			return -1
		}, segment.Text)
		if text != previousText || text == "" {
			previousText, runStart, consecutive = text, segment.StartMillis, 0
		}
		consecutive++
		if consecutive == 3 {
			assessment.RepeatedRunCount++
			assessment.IssueCount++
			if assessment.RepeatedRunCount <= maxReviewPositions {
				assessment.RepeatedPositionsMillis = append(assessment.RepeatedPositionsMillis, runStart)
			}
		}
		if segment.EndMillis-segment.StartMillis > qualityMaximumSegmentMillis {
			segmentTooLong = true
			assessment.IssueCount++
		}
		for _, character := range strings.TrimSpace(segment.Text) {
			if unicode.IsLetter(character) || unicode.IsDigit(character) {
				assessment.TextCharacterCount++
			}
		}
	}
	if assessment.RepeatedRunCount > 0 {
		assessment.Reasons = append(assessment.Reasons, QualityReasonRepeatedText)
	}
	if segmentTooLong {
		assessment.Reasons = append(assessment.Reasons, QualityReasonSegmentTooLong)
	}
	if assessment.DurationMillis >= qualityMinimumDurationMillis &&
		int64(assessment.TextCharacterCount)*1_000 < assessment.DurationMillis*qualityMinimumCharactersPerSecond {
		assessment.IssueCount++
		assessment.Reasons = append(assessment.Reasons, QualityReasonLowTextDensity)
	}
	if len(assessment.Reasons) > 0 {
		assessment.State = QualityReviewRecommended
	}
	if assessment.Validate() != nil {
		return QualityAssessment{}, ErrInvalidQualityAssessment
	}
	return assessment, nil
}

func (assessment QualityAssessment) Validate() error {
	legacy := assessment.PolicyReference == "transcript-quality@v1"
	encodingReview := assessment.PolicyReference == encodingQualityPolicyReference
	if encodingReview != (assessment.UndecodableTextCount > 0) || (encodingReview && assessment.SegmentCount == 0) ||
		(!legacy && !encodingReview && assessment.PolicyReference != QualityPolicyReference) || !assessment.State.Valid() || assessment.DurationMillis < 0 ||
		(assessment.SegmentCount > 0 && assessment.DurationMillis == 0) || assessment.SegmentCount < 0 ||
		(assessment.SegmentCount == 0 && assessment.UnresolvedTimingCount == 0) || assessment.TextCharacterCount < 0 || assessment.IssueCount < 0 || (assessment.State == QualityPassed && assessment.IssueCount > 0) {
		return ErrInvalidQualityAssessment
	}
	if (assessment.State == QualityPassed) != (len(assessment.Reasons) == 0) {
		return ErrInvalidQualityAssessment
	}
	seen := make(map[QualityReason]bool, len(assessment.Reasons))
	for _, reason := range assessment.Reasons {
		if !reason.Valid() || seen[reason] {
			return ErrInvalidQualityAssessment
		}
		seen[reason] = true
	}
	for _, evidence := range []struct {
		reason    QualityReason
		count     int
		positions []int64
	}{
		{QualityReasonUnresolvedTiming, assessment.UnresolvedTimingCount, assessment.UnresolvedPositionsMillis},
		{QualityReasonUndecodableText, assessment.UndecodableTextCount, assessment.UndecodablePositionsMillis},
		{QualityReasonRepeatedText, assessment.RepeatedRunCount, assessment.RepeatedPositionsMillis},
	} {
		if evidence.count < 0 || seen[evidence.reason] != (evidence.count > 0) || len(evidence.positions) != min(maxReviewPositions, evidence.count) || legacy && evidence.count > 0 {
			return ErrInvalidQualityAssessment
		}
		for _, at := range evidence.positions {
			if at < 0 || at > assessment.DurationMillis {
				return ErrInvalidQualityAssessment
			}
		}
	}
	if assessment.IssueCount < assessment.UnresolvedTimingCount+assessment.RepeatedRunCount+assessment.UndecodableTextCount {
		return ErrInvalidQualityAssessment
	}
	return nil
}
