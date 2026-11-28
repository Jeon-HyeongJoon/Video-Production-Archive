package organization

import (
	"crypto/sha256"
	"fmt"
	"os"
	"path"
	"slices"
	"strings"
	"testing"
	"time"

	"go.yaml.in/yaml/v3"

	"videoarchive/internal/core/vocabulary"
	"videoarchive/internal/core/worker"
)

const (
	shippedPolicyFile = "policies/classification-v4.yaml"
	examplePolicyFile = "policies/classification.example.yaml"
)

func outputSummary(disposition vocabulary.OrganizationDisposition, inputs int, profile string) string {
	var output string
	switch disposition {
	case vocabulary.OrganizationHold:
		output = "보류 (출력 0편)"
	case vocabulary.OrganizationCompileSourceSequence:
		output = "합본 1편"
	case vocabulary.OrganizationRenderRecordings:
		output = fmt.Sprintf("개별 %d편", inputs)
	default:
		output = string(disposition)
	}
	return output + ", 규격 " + profile
}

func profileLabel(ref string) string {
	switch ref {
	case "archive-1080p-20mbps@v1":
		return "20 Mbps"
	case "archive-1080p-6mbps@v1":
		return "6 Mbps"
	case "":
		return "없음"
	}
	return ref
}

func selectionFields(s *RenderSelection) (role, profile, basis string) {
	if s == nil {
		return "선택 없음", "", ""
	}
	return s.Role, s.ProfileReference, s.Basis
}

func fileEvidenceCount(d OrganizationDecision) int {
	if d.ClassificationEvidence == nil {
		return 0
	}
	return len(d.ClassificationEvidence.Files)
}

func roleStrength(s *SourceRoleEvidence) string {
	if s == nil {
		return "근거 없음"
	}
	return s.Role + "/" + s.Strength
}

func observedOutput(d OrganizationDecision) string {
	var profiles []string
	if d.ProfileReference != "" {
		profiles = append(profiles, profileLabel(d.ProfileReference))
	}
	for _, in := range d.Inputs {
		if s := in.RenderSelection; s != nil {
			if label := profileLabel(s.ProfileReference); !slices.Contains(profiles, label) {
				profiles = append(profiles, label)
			}
		}
	}
	if len(profiles) == 0 {
		profiles = []string{"없음"}
	}
	result := outputSummary(d.Disposition, len(d.Inputs), strings.Join(profiles, " / "))
	if len(d.HoldReasons) > 0 {
		result += fmt.Sprintf(" (보류 사유 %v)", d.HoldReasons)
	}
	return result
}

func checkDisposition(t *testing.T, file, input, checks string, d OrganizationDecision, want vocabulary.OrganizationDisposition, inputs int, profile string) {
	t.Helper()
	if d.Disposition != want {
		t.Fatalf("%s · 입력 %s\n  기대: %s\n  실제: %s\n  확인할 항목: %s", file, input, outputSummary(want, inputs, profile), observedOutput(d), checks)
	}
}

func checkPreview(t *testing.T, file, folder string, planned, decided *EventPreview) {
	t.Helper()
	describe := func(p *EventPreview) string {
		if p == nil {
			return "경로 없음"
		}
		return fmt.Sprintf("%s 아래 영상 %s, 자막 %s, 메타데이터 %s", p.Directory, p.Video, p.Subtitle, p.Metadata)
	}
	if planned == nil || decided == nil || *planned != *decided {
		t.Fatalf("%s · 입력 %s: 목록 미리보기와 결정 경로가 일치해야 합니다\n  목록 미리보기: %s\n  결정: %s", file, folder, describe(planned), describe(decided))
	}
}

// Apply fixture changes by YAML key. Comments, indentation, quoting and key
// order in the operator's copy do not participate in the test scenario.
func editPolicyFixture(t *testing.T, file, document string, changes map[string]any) string {
	t.Helper()
	var root map[string]any
	if err := yaml.Unmarshal([]byte(document), &root); err != nil {
		t.Fatalf("%s 검사용 편집본을 읽을 수 없습니다: %v", file, err)
	}
	for key, value := range changes {
		parts := strings.Split(key, ".")
		parent := root
		for _, part := range parts[:len(parts)-1] {
			var ok bool
			if parent, ok = parent[part].(map[string]any); !ok {
				t.Fatalf("%s 검사용 편집본에서 %s의 상위 키 %s를 찾을 수 없습니다", file, key, part)
			}
		}
		parent[parts[len(parts)-1]] = value
	}
	b, err := yaml.Marshal(root)
	if err != nil {
		t.Fatalf("%s 검사용 편집본을 작성할 수 없습니다: %v", file, err)
	}
	return string(b)
}

// Requirement: ORG-032
func TestEditableClassificationRulesSelectAndExplainMedia(t *testing.T) {
	parse := func(file, document string) *ClassificationRules {
		t.Helper()
		rules, err := ParseClassificationRules([]byte(document))
		if err != nil {
			t.Fatalf("%s 읽기 실패: %v", file, err)
		}
		if rules.YAML() != document {
			t.Fatalf("%s 원문 SHA-256 기대 %x, 실제 %x", file, sha256.Sum256([]byte(document)), sha256.Sum256([]byte(rules.YAML())))
		}
		return rules
	}
	shipped := DefaultClassificationYAML()
	defaults := parse(shippedPolicyFile, shipped)
	template, err := os.ReadFile("../../../" + examplePolicyFile)
	if err != nil {
		t.Fatal(err)
	}
	example := parse(examplePolicyFile, string(template))
	const (
		render = vocabulary.OrganizationRenderRecordings
		merge  = vocabulary.OrganizationCompileSourceSequence
		hold   = vocabulary.OrganizationHold
	)
	decide := func(file string, rules *ClassificationRules, folder string, duration, videoRate int64, names ...string) (OrganizationDecision, *ListingContext) {
		t.Helper()
		var inputs []Input
		list := worker.MediaFolderObservation{Folder: folder, VideoCount: len(names)}
		for _, n := range names {
			input := organizationInput(n, path.Join(folder, n), duration, videoRate, 1920, 1080)
			inputs = append(inputs, input)
			list.Videos = append(list.Videos, worker.MediaFileObservation{FileName: n, RelativePath: input.RelativePath, SizeBytes: uint64(input.Inspection.SizeBytes)})
		}
		ctx := rules.InspectListing("volume", worker.StorageObservation{DiscoveryRevision: 1, DiscoveryState: vocabulary.FolderDiscoveryReady, Folders: []worker.MediaFolderObservation{list}})[folder]
		decision, err := Classify(AutoRequest{
			DecisionID: "D", DecidedAt: time.Unix(1, 0), WorkspaceDriveID: "volume",
			Folder: folder, InputRevision: 1, EventContext: ctx.EventContext, Inputs: inputs, Policy: Policy{Version: 4, Rules: rules},
		})
		if err != nil {
			t.Fatalf("%s · 입력 %s/%s 분류 실패: %v", file, folder, strings.Join(names, ", "), err)
		}
		document := shipped
		if rules != nil {
			document = rules.YAML()
		}
		if want := fmt.Sprintf("%x", sha256.Sum256([]byte(document))); decision.ClassificationRulesSHA256 != want {
			t.Fatalf("%s · 입력 %s의 분류 정책 SHA-256 기대 %s, 실제 %q", file, folder, want, decision.ClassificationRulesSHA256)
		}
		return decision, ctx
	}
	for _, r := range []*ClassificationRules{nil, defaults} {
		const folder = "391216-행사/VJ"
		d, ctx := decide(shippedPolicyFile, r, folder, 9000, 31000000, "C0001.mov", "C0002.mov")
		checkDisposition(t, shippedPolicyFile, folder, "clues.vj.patterns의 VJ 표기, render.vj_mode, thresholds.sequence_min_files, thresholds.short_clip_max_ms", d, merge, 2, "20 Mbps")
		if d.ProfileReference != "archive-1080p-20mbps@v1" {
			t.Fatalf("%s · 입력 %s · render.vj_kbps 확인: 합본 1편 규격 기대 20 Mbps, 실제 %s", shippedPolicyFile, folder, profileLabel(d.ProfileReference))
		}
		checkPreview(t, shippedPolicyFile, folder, ctx.Preview, d.EventPreview)
	}
	const aliasFolder = "391216-행사/현장클립"
	original, _ := decide(shippedPolicyFile, defaults, aliasFolder, 9000, 31000000, "C0001.mov", "C0002.mov")
	checkDisposition(t, shippedPolicyFile, aliasFolder, "clues.vj.literals와 clues.vj.patterns에 현장클립이 포함되는지 확인", original, hold, 2, "없음")
	custom, ctx := decide(examplePolicyFile, example, aliasFolder, 9000, 31000000, "C0001.mov", "C0002.mov")
	check := "clues.vj.literals에 현장클립이 있는지, 같은 경로에 보류 단서가 있는지 확인"
	if custom.Disposition == merge {
		check = "render.vj_mode (예제의 개별 출력 설정은 individual)"
	}
	checkDisposition(t, examplePolicyFile, aliasFolder, check, custom, render, 2, "20 Mbps")
	outputs := custom.OccasionOutputs()
	if len(outputs) != 2 {
		t.Fatalf("%s · 입력 %s · render.vj_mode 및 행사 배치 확인: 개별 영상 경로 2개 기대, 실제 %d개 (%s)", examplePolicyFile, aliasFolder, len(outputs), observedOutput(custom))
	}
	checkPreview(t, examplePolicyFile, aliasFolder, ctx.Preview, &outputs[0].EventPreview)
	for _, input := range custom.Inputs {
		role, profile, basis := selectionFields(input.RenderSelection)
		if role != RoleSource || !strings.Contains(basis, "현장클립") {
			t.Fatalf("%s · 입력 %s · clues.vj.literals 확인\n  기대: VJ 원본 개별 1편, 20 Mbps, 근거에 현장클립 포함\n  실제: 역할 %s, 규격 %s, 근거 %q", examplePolicyFile, input.RelativePath, role, profileLabel(profile), basis)
		}
		if profile != "archive-1080p-20mbps@v1" {
			t.Fatalf("%s · 입력 %s · render.vj_kbps 확인: 개별 1편 규격 기대 20 Mbps, 실제 %s", examplePolicyFile, input.RelativePath, profileLabel(profile))
		}
	}
	undated, _ := decide(examplePolicyFile, example, "현장클립", 9000, 3000000, "master.mov")
	checkDisposition(t, examplePolicyFile, "현장클립/master.mov", "clues.vj.literals의 현장클립과 날짜 없는 폴더의 역할 근거", undated, render, 1, "20 Mbps")
	const editedExample = examplePolicyFile + " (검사용 편집본)"
	edited := editPolicyFixture(t, examplePolicyFile, string(template), map[string]any{
		"clues.vj.literals": []string{"현장클립", "Cut+A.1"}, "clues.recording.literals": []string{"녹화", "송출본"},
		"clues.capture_folder.literals": []string{"촬영물", "현장카드"}, "clues.hold.literals": []string{"수정본", "검토요청"},
		"thresholds.short_clip_max_ms": 10000, "thresholds.camera_min_video_bps": 3000000, "thresholds.long_recording_min_ms": 60000,
		"render.vj_mode": "individual", "render.vj_kbps": 6000, "render.recording_kbps": 20000,
	})
	rules := parse(editedExample, edited)
	for _, tc := range []struct {
		folder, name                        string
		ms, bps                             int64
		want                                vocabulary.OrganizationDisposition
		role, profile, text, hint, holdCode string
		checks                              string
	}{
		{"391216-행사/카드", "cut+a.1_01.mov", 9000, 1000000, render, RoleSource, "archive-1080p-6mbps@v1", "cut+a.1", "", "", "clues.vj.literals, render.vj_kbps"},
		{"391216-행사/카드", "cutaa01.mov", 9000, 1000000, hold, "", "", "", "", "", "clues.vj.literals의 +와 . 문자 일치"},
		{"391216-행사/카드", "송출본.mov", 9000, 1000000, render, RoleRecording, "archive-1080p-20mbps@v1", "송출본", "", "", "clues.recording.literals, render.recording_kbps"},
		{"현장카드", "파일명 손실된 파일 1.mov", 10000, 3000000, render, RoleSource, "archive-1080p-6mbps@v1", "3000000 bps", ShortCameraHint, "", "clues.capture_folder.literals, clues.lost_filename, thresholds.short_clip_max_ms, thresholds.camera_min_video_bps, render.vj_kbps"},
		{"현장카드", "파일명 손실된 파일 1.mov", 10000, 2999999, hold, "", "", "", "", "", "clues.lost_filename, thresholds.camera_min_video_bps"},
		{"현장카드", "중간길이.mov", 10001, 31000000, hold, "", "", "", "", "", "thresholds.short_clip_max_ms, thresholds.long_recording_min_ms"},
		{"현장카드", "연속촬영.mov", 60000, 1000000, render, RoleRecording, "archive-1080p-20mbps@v1", "60000 ms", LongRecordingHint, "", "clues.capture_folder.literals, thresholds.long_recording_min_ms, render.recording_kbps"},
		{"현장카드", "cut+a.1_송출본.mov", 9000, 1000000, hold, "", "", "cut+a.1", "", "FILENAME_ROLE_CONFLICT", "clues.vj.literals와 clues.recording.literals의 파일명 충돌"},
		{"현장클립", "검토요청.mov", 9000, 1000000, hold, "", "", "검토요청", "", "POLICY_HOLD_CLUE", "clues.hold.literals"},
		{"현장클립/M4ROOT/SUB", "1.mov", 9000, 1000000, hold, "", "", "", "", "UNPAIRED_PROXY", "프록시 원본 대응 및 담당자 확인 조건"},
	} {
		d, _ := decide(editedExample, rules, tc.folder, tc.ms, tc.bps, tc.name)
		input := path.Join(tc.folder, tc.name)
		checkDisposition(t, editedExample, input, tc.checks, d, tc.want, 1, profileLabel(tc.profile))
		if len(d.Inputs) != 1 {
			t.Fatalf("%s · 입력 %s: 검사 원본 1개 기대, 실제 %d개", editedExample, input, len(d.Inputs))
		}
		in := d.Inputs[0]
		if in.MetadataHint != tc.hint {
			t.Errorf("%s · 입력 %s · %s 확인: 검사 단서 기대 %q, 실제 %q (%d ms, %d bps)", editedExample, input, tc.checks, tc.hint, in.MetadataHint, tc.ms, tc.bps)
		}
		if tc.want == render {
			s := in.RenderSelection
			if s == nil || s.Role != tc.role || s.ProfileReference != tc.profile || !strings.Contains(s.Basis, tc.text) {
				role, profile, basis := selectionFields(s)
				t.Errorf("%s · 입력 %s · %s 확인\n  기대: 개별 1편, 역할 %s, 규격 %s, 근거에 %q 포함\n  실제: 역할 %s, 규격 %s, 근거 %q", editedExample, input, tc.checks, tc.role, profileLabel(tc.profile), tc.text, role, profileLabel(profile), basis)
			}
		} else if tc.want == hold {
			if in.RenderSelection != nil || len(d.Actions) > 0 || d.ClassificationEvidence == nil || len(d.ClassificationEvidence.Files) != 1 {
				t.Fatalf("%s · 입력 %s · %s 확인: 보류 시 출력 0편, 실행 단계 0개와 원본별 근거 1개 기대. 실제 %s, 실행 단계 %v, 원본별 근거 %d개", editedExample, input, tc.checks, observedOutput(d), d.Actions, fileEvidenceCount(d))
			}
			f := d.ClassificationEvidence.Files[0]
			if !slices.Contains(f.Basis, in.Inspection.ID) {
				t.Errorf("%s · 입력 %s: 보류 근거에 검사 ID %q 기대, 실제 근거 %q", editedExample, input, in.Inspection.ID, f.Basis)
			}
			if tc.holdCode != "" && (tc.holdCode != f.ReasonCode || !strings.Contains(strings.Join(f.Basis, " "), tc.text)) {
				t.Errorf("%s · 입력 %s · %s 확인: 보류 사유 %q와 근거 단서 %q 기대, 실제 사유 %q, 근거 %q", editedExample, input, tc.checks, tc.holdCode, tc.text, f.ReasonCode, f.Basis)
			}
		}
	}
	const editedDefault = shippedPolicyFile + " (검사용 편집본)"
	replaced := parse(editedDefault, editPolicyFixture(t, shippedPolicyFile, shipped, map[string]any{"clues.vj.patterns": []string{"(^|/)cam-[0-9]+(/|$)"}}))
	for _, tc := range []struct {
		folder string
		want   vocabulary.OrganizationDisposition
	}{
		{"391216-행사/VJ", hold}, {"391216-행사/cam-17", render},
	} {
		d, _ := decide(editedDefault, replaced, tc.folder, 9000, 1000000, "master.mov")
		profile := "없음"
		if tc.want == render {
			profile = "20 Mbps"
		}
		checkDisposition(t, editedDefault, path.Join(tc.folder, "master.mov"), "clues.vj.patterns의 cam-숫자 폴더 정규식", d, tc.want, 1, profile)
	}
	for _, label := range []string{"리허설", "타임랩스", "인터벌", "편집", "요약본", "참고자료"} {
		folder := "391216-행사/" + label
		d, _ := decide(shippedPolicyFile, defaults, folder, 9000, 1000000, "master.mov")
		historical := AssessSourceRole(folder, []string{"master.mov"})
		checkDisposition(t, shippedPolicyFile, path.Join(folder, "master.mov"), "clues.hold와 clues.hold_folder의 검토 단서", d, hold, 1, "없음")
		if d.SourceRole == nil || d.SourceRole.Role != historical.Role || d.SourceRole.Strength != historical.Strength {
			t.Errorf("%s · 입력 %s · clues.hold, clues.hold_folder 확인: 보류 역할/근거 수준 기대 %s/%s, 실제 %s", shippedPolicyFile, folder, historical.Role, historical.Strength, roleStrength(d.SourceRole))
		}
	}
	for _, changes := range []map[string]any{
		{"other": "value"}, {"version": 3},
		{"clues.unknown": map[string]any{"literals": []string{}, "patterns": []string{}}},
		{"clues.vj.literal": []string{}}, {"clues.vj.literals": []int{42}}, {"clues.vj.literals": []string{" "}}, {"clues.vj.literals": nil},
		{"clues.vj.patterns": []string{"("}}, {"clues.vj.patterns": []string{".*"}},
		{"thresholds.sequence_min_files": 1}, {"thresholds.camera_min_width_px": 0},
		{"thresholds.long_recording_min_ms": 180000, "thresholds.short_clip_max_ms": 180000},
		{"render.vj_mode": "merge_all"}, {"render.vj_mode": "merge_verified", "render.vj_kbps": 6000}, {"render.recording_kbps": 7000},
	} {
		invalid := editPolicyFixture(t, shippedPolicyFile, shipped, changes)
		if _, err := ParseClassificationRules([]byte(invalid)); err == nil {
			t.Fatalf("%s 검사용 편집본: %v 설정은 거부해야 하지만 허용되었습니다", shippedPolicyFile, changes)
		}
	}
	base := editPolicyFixture(t, shippedPolicyFile, shipped, nil)
	for _, tc := range []struct{ suffix, problem string }{
		{"\n---\n", "두 번째 빈 문서"}, {"\n---\nversion: 4", "두 번째 문서"}, {"\nversion: 4", "version 중복"},
	} {
		if _, err := ParseClassificationRules([]byte(base + tc.suffix)); err == nil {
			t.Fatalf("%s 검사용 편집본: %s를 거부해야 하지만 허용되었습니다", shippedPolicyFile, tc.problem)
		}
	}
}
