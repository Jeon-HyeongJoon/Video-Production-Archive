package transcription

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"regexp"
	"strings"
	"unicode/utf8"

	"videoarchive/internal/core/archive"
	"videoarchive/internal/core/vocabulary"
)

var (
	ErrInvalidProfile    = errors.New("transcription profile is incomplete or invalid")
	ErrInvalidContent    = errors.New("transcript content is incomplete or invalid")
	ErrInvalidTranscript = errors.New("transcript does not match its STT provenance")
	ErrInvalidSearch     = errors.New("transcript search text is empty")
)

var (
	profileIDPattern = regexp.MustCompile(`^[a-z0-9][a-z0-9-]*$`)
	modelIDPattern   = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]*$`)
	languagePattern  = regexp.MustCompile(`^[a-z]{2,3}$`)
)

// Profile is a versioned, resource-bounded whisper.cpp parameter set. The
// resolved model file path belongs to the Adapter and is not part of this
// portable domain value.
type Profile struct {
	ID          string `json:"id"`
	Version     uint32 `json:"version"`
	ModelID     string `json:"model_id"`
	Language    string `json:"language"`
	ThreadCount int    `json:"thread_count"`
}

func NewProfile(source Profile) (Profile, error) {
	profile := source
	profile.ID = strings.ToLower(strings.TrimSpace(source.ID))
	profile.ModelID = strings.ToLower(strings.TrimSpace(source.ModelID))
	profile.Language = strings.ToLower(strings.TrimSpace(source.Language))
	if !profileIDPattern.MatchString(profile.ID) || profile.Version == 0 ||
		!modelIDPattern.MatchString(profile.ModelID) ||
		(profile.Language != "auto" && !languagePattern.MatchString(profile.Language)) ||
		profile.ThreadCount < 1 || profile.ThreadCount > 16 {
		return Profile{}, ErrInvalidProfile
	}
	return profile, nil
}

func (profile Profile) Reference() string {
	return fmt.Sprintf("%s@v%d", profile.ID, profile.Version)
}

type Segment struct {
	Sequence    uint32 `json:"sequence"`
	StartMillis int64  `json:"start_millis"`
	EndMillis   int64  `json:"end_millis"`
	Text        string `json:"text"`
}

// UnresolvedTiming preserves the engine's point on the original timeline.
type UnresolvedTiming struct {
	AtMillis int64  `json:"at_millis"`
	Text     string `json:"text"`
}

// UndecodableText preserves the exact quoted engine token for review.
// The byte slice is base64-encoded in the published JSON.
type UndecodableText struct {
	StartMillis int64  `json:"start_millis"`
	EndMillis   int64  `json:"end_millis"`
	RawJSON     []byte `json:"raw_json_base64"`
}

type Content struct {
	UndecodableText  []UndecodableText  `json:"undecodable_text,omitempty"`
	UnresolvedTiming []UnresolvedTiming `json:"unresolved_timing,omitempty"`
	Language         string             `json:"language"`
	Segments         []Segment          `json:"segments"`
}

func NewContent(language string, source []Segment) (Content, error) {
	return (Content{Language: language, Segments: source}).Normalize()
}

func (source Content) Normalize() (Content, error) {
	language := strings.ToLower(strings.TrimSpace(source.Language))
	segments := make([]Segment, len(source.Segments))
	copy(segments, source.Segments)
	if len(source.UndecodableText) > 0 && len(segments) == 0 {
		return Content{}, ErrInvalidContent
	}
	var undecodable []UndecodableText
	for _, cue := range source.UndecodableText {
		if cue.StartMillis < 0 || cue.EndMillis <= cue.StartMillis || len(cue.RawJSON) < 2 ||
			cue.RawJSON[0] != '"' || utf8.Valid(cue.RawJSON) || !json.Valid(cue.RawJSON) {
			return Content{}, ErrInvalidContent
		}
		cue.RawJSON = bytes.Clone(cue.RawJSON)
		undecodable = append(undecodable, cue)
	}
	points := append([]UnresolvedTiming(nil), source.UnresolvedTiming...)
	for i := range points {
		points[i].Text = strings.TrimSpace(points[i].Text)
		if points[i].AtMillis < 0 || points[i].Text == "" {
			return Content{}, ErrInvalidContent
		}
	}
	var previousEnd int64
	for index := range segments {
		segment := &segments[index]
		segment.Text = strings.TrimSpace(segment.Text)
		if segment.Sequence != uint32(index+1) || segment.StartMillis < 0 || segment.EndMillis <= segment.StartMillis ||
			(index > 0 && segment.StartMillis < previousEnd) || segment.Text == "" {
			return Content{}, ErrInvalidContent
		}
		previousEnd = segment.EndMillis
	}
	if !languagePattern.MatchString(language) || (len(segments) == 0 && len(points) == 0) {
		return Content{}, ErrInvalidContent
	}
	return Content{Language: language, Segments: segments, UnresolvedTiming: points, UndecodableText: undecodable}, nil
}

// Transcript is a published Artifact with a stable, searchable timed-content
// view. Artifact owns file lifecycle and provenance; Transcript owns STT
// language and segment meaning.
type Transcript struct {
	Artifact       archive.Artifact `json:"artifact"`
	ProfileID      string           `json:"profile_id"`
	ProfileVersion uint32           `json:"profile_version"`
	Content        Content          `json:"content"`
}

func NewTranscript(artifact archive.Artifact, profile Profile, source Content) (Transcript, error) {
	normalizedProfile, err := NewProfile(profile)
	if err != nil {
		return Transcript{}, err
	}
	content, err := source.Normalize()
	if err != nil || artifact.ValidateDerived() != nil || artifact.Origin.ProcessingKind != vocabulary.ProcessingSTT ||
		artifact.Origin.ProfileVersion != normalizedProfile.Reference() || len(artifact.Origin.InputArtifactIDs) != 1 ||
		(normalizedProfile.Language != "auto" && content.Language != normalizedProfile.Language) {
		return Transcript{}, ErrInvalidTranscript
	}
	return Transcript{
		Artifact: artifact, ProfileID: normalizedProfile.ID, ProfileVersion: normalizedProfile.Version, Content: content,
	}, nil
}

func (transcript Transcript) Validate() error {
	content, err := transcript.Content.Normalize()
	if err != nil || !profileIDPattern.MatchString(transcript.ProfileID) || transcript.ProfileVersion == 0 ||
		transcript.Artifact.ValidateDerived() != nil || transcript.Artifact.Origin.ProcessingKind != vocabulary.ProcessingSTT ||
		transcript.Artifact.Origin.ProfileVersion != fmt.Sprintf("%s@v%d", transcript.ProfileID, transcript.ProfileVersion) ||
		len(transcript.Artifact.Origin.InputArtifactIDs) != 1 || !reflect.DeepEqual(content, transcript.Content) {
		return ErrInvalidTranscript
	}
	return nil
}

func NormalizeSearchText(value string) (string, error) {
	value = strings.ToLower(strings.TrimSpace(value))
	if value == "" {
		return "", ErrInvalidSearch
	}
	return value, nil
}

type SearchHit struct {
	OriginalAssetID string  `json:"original_asset_id"`
	TranscriptID    string  `json:"transcript_id"`
	Segment         Segment `json:"segment"`
}
