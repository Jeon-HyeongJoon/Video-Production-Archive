package organization

import (
	"bytes"
	"crypto/sha256"
	"fmt"
	"io"
	"maps"
	"regexp"
	"slices"
	"strings"

	"go.yaml.in/yaml/v3"

	"videoarchive/policies"
)

// DefaultClassificationYAML returns the exact bytes embedded at build time.
func DefaultClassificationYAML() string { return policies.ClassificationV4() }

type clueDocument struct {
	Literals []string `yaml:"literals"`
	Patterns []string `yaml:"patterns"`
}

type classificationThresholds struct {
	ShortClipMaxMS      int64 `yaml:"short_clip_max_ms"`
	CameraMinWidthPX    int   `yaml:"camera_min_width_px"`
	CameraMinHeightPX   int   `yaml:"camera_min_height_px"`
	CameraMinVideoBPS   int64 `yaml:"camera_min_video_bps"`
	LongRecordingMinMS  int64 `yaml:"long_recording_min_ms"`
	PositionMinWidthPX  int   `yaml:"position_min_width_px"`
	PositionMinHeightPX int   `yaml:"position_min_height_px"`
	SequenceMinFiles    int   `yaml:"sequence_min_files"`
}

type renderChoices struct {
	VJMode        string `yaml:"vj_mode"`
	VJKbps        int    `yaml:"vj_kbps"`
	RecordingKbps int    `yaml:"recording_kbps"`
}

type ruleDocument struct {
	Version    uint32                   `yaml:"version"`
	Clues      map[string]clueDocument  `yaml:"clues"`
	Thresholds classificationThresholds `yaml:"thresholds"`
	Render     renderChoices            `yaml:"render"`
}

type clueMatcher struct {
	literals []string
	patterns []*regexp.Regexp
}

// match returns the literal or text actually observed in a normalized path/name.
func (c clueMatcher) match(s string) string {
	for _, word := range c.literals {
		if strings.Contains(s, word) {
			return word
		}
	}
	for _, pattern := range c.patterns {
		if text := pattern.FindString(s); text != "" {
			return text
		}
	}
	return ""
}

func compileClues(key string, doc clueDocument) (clueMatcher, error) {
	var matcher clueMatcher
	for i, word := range doc.Literals {
		if strings.TrimSpace(word) == "" {
			return matcher, fmt.Errorf("clues.%s.literals[%d] = %q. 찾을 단어를 입력하거나 이 항목을 지우세요", key, i, word)
		}
		matcher.literals = append(matcher.literals, strings.ToLower(word))
	}
	for i, expr := range doc.Patterns {
		if strings.TrimSpace(expr) == "" {
			return matcher, fmt.Errorf("clues.%s.patterns[%d] = %q. 찾을 정규식을 입력하거나 이 항목을 지우세요", key, i, expr)
		}
		re, err := regexp.Compile("(?i)" + expr)
		if err != nil {
			return matcher, fmt.Errorf("clues.%s.patterns[%d] = %q. Go 정규식 문법을 확인하세요 (%w)", key, i, expr, err)
		}
		if re.MatchString("") {
			return matcher, fmt.Errorf("clues.%s.patterns[%d] = %q. 빈 문자열에도 일치합니다. 한 글자 이상 있어야 일치하도록 수정하세요", key, i, expr)
		}
		matcher.patterns = append(matcher.patterns, re)
	}
	return matcher, nil
}

// ClassificationRules is an immutable, validated v4 rule set. Its digest
// identifies the original YAML including comments and line endings.
type ClassificationRules struct {
	digest                                               string
	sourceYAML                                           string
	vj, recording, recordingChannel, captureFolder       clueMatcher
	hold, holdFolder, cameraFilename, lostFilename       clueMatcher
	cameraFolder, recordedInputFilename, capturePathHint clueMatcher
	thresholds                                           classificationThresholds
	render                                               renderChoices
}

func (r *ClassificationRules) YAML() string { return r.sourceYAML }

type clueGroups map[string]*clueMatcher

func (r *ClassificationRules) clueGroups() clueGroups {
	return clueGroups{
		"vj": &r.vj, "recording": &r.recording, "recording_channel": &r.recordingChannel,
		"capture_folder": &r.captureFolder, "capture_path_hint": &r.capturePathHint,
		"hold": &r.hold, "hold_folder": &r.holdFolder,
		"camera_folder": &r.cameraFolder, "camera_filename": &r.cameraFilename,
		"recorded_input_filename": &r.recordedInputFilename, "lost_filename": &r.lostFilename,
	}
}

func (r *ClassificationRules) effective() *ClassificationRules {
	if r == nil {
		return shippedRules
	}
	return r
}

func (r *ClassificationRules) recordingClue(s string) string {
	if clue := r.recording.match(s); clue != "" {
		return clue
	}
	return r.recordingChannel.match(s)
}

func (r *ClassificationRules) captureClue(folder string) string {
	if clue := r.captureFolder.match(folder); clue != "" {
		return clue
	}
	return r.capturePathHint.match(folder)
}

func ParseClassificationRules(data []byte) (*ClassificationRules, error) {
	var tree yaml.Node
	decoder := yaml.NewDecoder(bytes.NewReader(data))
	if err := decoder.Decode(&tree); err != nil {
		if err == io.EOF {
			return nil, fmt.Errorf("분류 규칙 파일이 비어 있습니다. v4 YAML 문서를 입력하세요")
		}
		return nil, fmt.Errorf("분류 규칙 YAML을 읽을 수 없습니다 (%w)", err)
	}
	rules := &ClassificationRules{}
	groups := rules.clueGroups()
	if err := groups.checkDocument(tree.Content[0]); err != nil {
		return nil, err
	}
	var extra yaml.Node
	if err := decoder.Decode(&extra); err != io.EOF {
		if err != nil {
			return nil, fmt.Errorf("분류 규칙 YAML을 읽을 수 없습니다 (%w)", err)
		}
		return nil, fmt.Errorf("%d행에서 두 번째 YAML 문서가 시작됩니다. 한 파일에 분류 규칙 문서 하나만 넣으세요", extra.Line)
	}
	var doc ruleDocument
	if err := tree.Decode(&doc); err != nil {
		return nil, fmt.Errorf("분류 규칙 YAML을 읽을 수 없습니다 (%w)", err)
	}
	if doc.Version != DrivePolicyVersion {
		return nil, fmt.Errorf("version = %d. 지원하는 버전은 %d입니다", doc.Version, DrivePolicyVersion)
	}
	t := doc.Thresholds
	for _, limit := range []struct {
		key            string
		value, minimum int64
	}{
		{"short_clip_max_ms", t.ShortClipMaxMS, 1}, {"camera_min_width_px", int64(t.CameraMinWidthPX), 1},
		{"camera_min_height_px", int64(t.CameraMinHeightPX), 1}, {"camera_min_video_bps", t.CameraMinVideoBPS, 1},
		{"long_recording_min_ms", t.LongRecordingMinMS, 1}, {"position_min_width_px", int64(t.PositionMinWidthPX), 1},
		{"position_min_height_px", int64(t.PositionMinHeightPX), 1}, {"sequence_min_files", int64(t.SequenceMinFiles), 2},
	} {
		if limit.value < limit.minimum {
			return nil, fmt.Errorf("thresholds.%s = %d. %d 이상의 정수를 입력하세요", limit.key, limit.value, limit.minimum)
		}
	}
	if t.LongRecordingMinMS <= t.ShortClipMaxMS {
		return nil, fmt.Errorf("thresholds.long_recording_min_ms = %d. thresholds.short_clip_max_ms(%d)보다 큰 값을 밀리초로 입력하세요", t.LongRecordingMinMS, t.ShortClipMaxMS)
	}
	r := doc.Render
	if r.VJMode != "merge_verified" && r.VJMode != "individual" {
		return nil, fmt.Errorf("render.vj_mode = %q. merge_verified 또는 individual을 입력하세요", r.VJMode)
	}
	if r.VJKbps != 6000 && r.VJKbps != 20000 {
		return nil, fmt.Errorf("render.vj_kbps = %d. 6000 또는 20000을 입력하세요 (kbps)", r.VJKbps)
	}
	if r.RecordingKbps != 6000 && r.RecordingKbps != 20000 {
		return nil, fmt.Errorf("render.recording_kbps = %d. 6000 또는 20000을 입력하세요 (kbps)", r.RecordingKbps)
	}
	if r.VJMode == "merge_verified" && r.VJKbps != 20000 {
		return nil, fmt.Errorf("render.vj_kbps = %d. render.vj_mode가 %q이면 20000을 입력하세요. 6000을 쓰려면 render.vj_mode를 individual로 바꾸세요", r.VJKbps, r.VJMode)
	}
	rules.thresholds, rules.render = t, r
	rules.sourceYAML, rules.digest = string(data), fmt.Sprintf("%x", sha256.Sum256(data))
	for _, key := range slices.Sorted(maps.Keys(groups)) {
		matcher, err := compileClues(key, doc.Clues[key])
		if err != nil {
			return nil, err
		}
		*groups[key] = matcher
	}
	return rules, nil
}

var shippedRules = func() *ClassificationRules {
	rules, err := ParseClassificationRules([]byte(DefaultClassificationYAML()))
	if err != nil {
		panic(fmt.Errorf("policies/classification-v4.yaml: %w", err))
	}
	return rules
}()
