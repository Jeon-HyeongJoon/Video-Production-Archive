package organization

import (
	"path"
	"slices"
	"strings"
	"testing"
	"time"

	"videoarchive/internal/core/vocabulary"
)

// Requirement: ORG-029
func TestSelectedCaptureInputsPinProfilesByRoleAcrossDrives(t *testing.T) {
	defaults, err := ParseClassificationRules([]byte(DefaultClassificationYAML()))
	if err != nil {
		t.Fatalf("%s 읽기 실패: %v", shippedPolicyFile, err)
	}
	const capture = "37년도/# 1. 교회 촬영물/370105-남양주-주일정오예배_촬영-본당"
	type file struct {
		name              string
		duration, bitrate int64
		width, height     int
	}
	short := file{"C0002.MP4", 12000, 28_000_000, 1920, 1080}
	first := short
	first.name = "C0001.MP4"
	gap := short
	gap.name = "C0004.MP4"
	mixedFormat := short
	mixedFormat.width, mixedFormat.height = 3840, 2160
	const card = "촬영물/391216-행사/카드1"
	named := func(name string) file {
		f := short
		f.name = name
		return f
	}
	conflict := named("VJ-소스컷_PGM-녹화.mp4")
	// These names and measurements reproduce the five inspected inputs from
	// the Namyangju run; the checksum and asset identity stay separate per file.
	mixed := []file{
		{"금곡 138기.mp4", 1755887, 216928, 854, 480}, {"금곡138기.mp4", 1755887, 216928, 854, 480},
		{"파일명 손실된 파일 (273).mov", 9010, 97864653, 3840, 2160}, {"파일명 손실된 파일 (300).mov", 11545, 29811092, 1920, 1080}, {"파일명 손실된 파일 (343).mov", 12913, 29560207, 1920, 1080},
	}
	const render = vocabulary.OrganizationRenderRecordings
	const sequence = vocabulary.OrganizationCompileSourceSequence
	const hold = vocabulary.OrganizationHold
	for _, tc := range []struct {
		name, folder string
		files        []file
		version      uint32
		want         vocabulary.OrganizationDisposition
		roles        []string
		checks       string
	}{
		{"mixed event", capture, mixed, 4, render, []string{RoleRecording, RoleRecording, RoleSource, RoleSource, RoleSource}, "clues.capture_folder, clues.lost_filename, thresholds.short_clip_max_ms, thresholds.camera_min_video_bps, thresholds.long_recording_min_ms"},
		{"pinned previous policy", capture, mixed, 3, hold, nil, "기존 정책 v3의 역할·행사 확인 조건"},
		{"undated capture on another drive", "촬영물/개막식", []file{first}, 4, render, []string{RoleSource}, "clues.capture_folder, thresholds.short_clip_max_ms"},
		{"one capture", capture, []file{short}, 4, render, []string{RoleSource}, "clues.capture_folder, thresholds.short_clip_max_ms"},
		{"VJ sequence on another drive", "다른행사/VJ", []file{short, first}, 4, sequence, []string{RoleSource, RoleSource}, "clues.vj, render.vj_mode, thresholds.sequence_min_files, thresholds.short_clip_max_ms"},
		{"unverified order preserves VJ cuts", "다른행사/VJ", []file{short, gap}, 4, render, []string{RoleSource, RoleSource}, "render.vj_mode와 컷 번호 연속성"},
		{"incompatible consecutive VJ cuts", "다른행사/VJ", []file{first, mixedFormat}, 4, render, []string{RoleSource, RoleSource}, "render.vj_mode와 원본 해상도 호환성"},
		{"v3 holds incompatible consecutive VJ cuts", "다른행사/VJ", []file{first, mixedFormat}, 3, hold, nil, "기존 정책 v3의 합본 호환성"},
		{"program recordings", capture + "/PGM", []file{short, first}, 4, render, []string{RoleRecording, RoleRecording}, "clues.recording, clues.recording_channel"},
		{"recorder name", "380101-행사/녹화본", []file{first}, 4, render, []string{RoleRecording}, "clues.recording.literals"},
		{"proxy", capture + "/M4ROOT/SUB", []file{short}, 4, hold, nil, "카메라 SUB 경로와 원본 대응"},
		{"format bucket", "37년도/영상_mov", mixed, 4, hold, nil, "형식별 묶음 폴더의 행사·순서 확인"},
		{"reference", capture + "/편집/Output", []file{short}, 4, hold, nil, "clues.hold_folder 및 편집 출력 폴더"},
		{"conflicting roles", "다른행사/VJ/PGM", []file{short}, 4, hold, nil, "clues.vj와 clues.recording_channel의 경로 충돌"},
		{"explicit PGM filename", card, []file{named("PGM-녹화.mp4")}, 4, render, []string{RoleRecording}, "clues.recording, clues.recording_channel"},
		{"explicit VJ filename", card, []file{named("VJ-소스컷.mp4")}, 4, render, []string{RoleSource}, "clues.vj.patterns"},
		{"PGM with generic capture word", card, []file{named("PGM_촬영.mp4")}, 4, render, []string{RoleRecording}, "clues.recording, clues.capture_path_hint"},
		{"VJ with embedded pgm letters", card, []file{named("VJ_Alpgmnotes.mp4")}, 4, render, []string{RoleSource}, "clues.vj.patterns, clues.recording.patterns의 단어 경계"},
		{"conflict within one filename", card, []file{conflict}, 4, hold, nil, "clues.vj와 clues.recording의 파일명 충돌"},
		{"VJ and full recording aliases conflict", card, []file{named("VJ_풀영상.mp4")}, 4, hold, nil, "clues.vj와 clues.recording_channel의 파일명 충돌"},
		{"VJ filename disagrees with verified position", capture + "/천장캠", []file{{"VJ-소스컷.mov", 1600000, 18000000, 1920, 1080}}, 4, hold, nil, "clues.vj와 위치 녹화 채널의 역할 충돌"},
		{"recording at verified position", capture + "/천장캠", []file{{"camera.mov", 1600000, 18000000, 1920, 1080}}, 4, render, []string{RoleRecording}, "thresholds.long_recording_min_ms, thresholds.position_min_width_px, thresholds.position_min_height_px 및 형제 채널"},
		{"conflict on undated capture card", "촬영물/카드1", []file{conflict}, 4, hold, nil, "clues.vj와 clues.recording의 파일명 충돌"},
		{"previous policy uses explicit PGM folder", card + "/PGM", []file{conflict}, 3, render, []string{RoleRecording}, "기존 정책 v3의 명시적 PGM 폴더"},
		{"conflict holds independently identified sibling", card, []file{named("PGM-녹화.mp4"), conflict}, 4, hold, nil, "clues.vj와 clues.recording의 파일명 충돌"},
		{"unknown role", "380102-자료/미확인", []file{short}, 4, hold, nil, "clues.vj, clues.recording 및 폴더 역할 근거"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			policy := DefaultPolicy()
			policy.Version = tc.version
			source := "기존 정책 v3 (YAML 미적용)"
			if tc.version == DrivePolicyVersion {
				policy.Rules = defaults
				source = shippedPolicyFile
			}
			req := AutoRequest{DecisionID: "DECISION", WorkspaceDriveID: "DRIVE", Folder: tc.folder, InputRevision: 11, Policy: policy, DecidedAt: time.Unix(100, 0)}
			anchor, _ := eventAnchor(tc.folder)
			req.EventContext = EventContext{InputRevision: 11, EventFolder: anchor}
			if path.Base(tc.folder) == "천장캠" {
				req.EventContext.ChannelFolders = []string{capture + "/PGM"}
			}
			for _, f := range tc.files {
				req.Inputs = append(req.Inputs, organizationInput(f.name, path.Join(tc.folder, f.name), f.duration, f.bitrate, f.width, f.height))
			}
			d, err := Classify(req)
			if err != nil {
				t.Fatalf("%s · 입력 %s 분류 실패: %v", source, tc.folder, err)
			}
			input := tc.folder
			if len(tc.files) == 1 {
				input = path.Join(tc.folder, tc.files[0].name)
			}
			var profiles []string
			if slices.Contains(tc.roles, RoleRecording) {
				profiles = append(profiles, "6 Mbps")
			}
			if slices.Contains(tc.roles, RoleSource) {
				profiles = append(profiles, "20 Mbps")
			}
			if len(profiles) == 0 {
				profiles = []string{"없음"}
			}
			checkDisposition(t, source, input, tc.checks, d, tc.want, len(tc.files), strings.Join(profiles, " / "))
			if tc.want == hold {
				if len(d.Actions) != 0 || d.ProfileReference != "" || d.ClassificationEvidence == nil {
					t.Fatalf("%s · 입력 %s · %s 확인: 보류 시 실행 단계와 규격 없이 원본별 근거를 기대. 실제 단계 %v, 규격 %s, 근거 %d개", source, input, tc.checks, d.Actions, profileLabel(d.ProfileReference), fileEvidenceCount(d))
				}
				for _, v := range d.Inputs {
					var conflictCode string
					if path.Base(tc.folder) == "천장캠" {
						conflictCode = "FOLDER_FILE_ROLE_CONFLICT"
					}
					if path.Base(v.RelativePath) == conflict.name {
						conflictCode = "FILENAME_ROLE_CONFLICT"
					}
					if conflictCode != "" {
						var evidence FileEvidence
						for _, f := range d.ClassificationEvidence.Files {
							if f.RelativePath == v.RelativePath {
								evidence = f
								break
							}
						}
						if evidence.ReasonCode != conflictCode || evidence.NextCheck != "CHECK_SOURCE_OR_RECORDING" || !slices.Contains(evidence.Basis, v.Inspection.ID) {
							t.Fatalf("%s · 입력 %s · %s 확인: 보류 사유 %s, 다음 확인 CHECK_SOURCE_OR_RECORDING, 검사 ID %s 기대. 실제 사유 %q, 다음 확인 %q, 근거 %q", source, v.RelativePath, tc.checks, conflictCode, v.Inspection.ID, evidence.ReasonCode, evidence.NextCheck, evidence.Basis)
						}
					}
					if v.RenderSelection != nil {
						t.Fatalf("%s · 입력 %s: 보류 시 출력 0편과 규격 없음 기대, 실제 렌더 선택 %s, 규격 %s", source, v.RelativePath, v.RenderSelection.Role, profileLabel(v.RenderSelection.ProfileReference))
					}
				}
				return
			}
			if len(d.Inputs) != len(tc.files) || len(d.Inputs) != len(d.OrderedOriginalAssetIDs) {
				t.Fatalf("%s · 입력 %s: 원본 및 순서 ID 각각 %d개 기대, 실제 원본 %d개, ID %d개", source, input, len(tc.files), len(d.Inputs), len(d.OrderedOriginalAssetIDs))
			}
			for i, v := range d.Inputs {
				role := tc.roles[i]
				if tc.version == ContextPolicyVersion {
					if d.SourceRole == nil || d.SourceRole.Role != role || d.ProfileReference != mustOrganizationProfile(6_000).Reference() || v.RenderSelection != nil {
						t.Fatalf("%s · 입력 %s: 폴더 역할 %s, 개별 1편 6 Mbps와 파일별 선택 없음 기대. 실제 %s, 폴더 역할 %s, 파일별 선택 있음=%t", source, v.RelativePath, role, observedOutput(d), roleStrength(d.SourceRole), v.RenderSelection != nil)
					}
					continue
				}
				target := 6_000
				if role == RoleSource {
					target = 20_000
				}
				actualRole, actualProfile, basis := selectionFields(v.RenderSelection)
				if actualRole != role {
					t.Fatalf("%s · 입력 %s · %s 확인: 역할 %s, 규격 %s 기대. 실제 역할 %s, 규격 %s, 근거 %q", source, v.RelativePath, tc.checks, role, profileLabel(mustOrganizationProfile(target).Reference()), actualRole, profileLabel(actualProfile), basis)
				}
				if want := mustOrganizationProfile(target).Reference(); actualProfile != want {
					key := "render.recording_kbps"
					if role == RoleSource {
						key = "render.vj_kbps"
					}
					t.Fatalf("%s · 입력 %s · %s 확인\n  기대: %s (해당 원본)\n  실제: %s (해당 원본)", source, v.RelativePath, key, outputSummary(tc.want, len(tc.files), profileLabel(want)), outputSummary(d.Disposition, len(d.Inputs), profileLabel(actualProfile)))
				}
				if basis == "" || v.Inspection.ID == "" || v.OriginalAssetID != d.OrderedOriginalAssetIDs[i] {
					t.Fatalf("%s · 입력 %s: 근거와 검사 ID 및 순서 ID %s 기대. 실제 근거 %q, 검사 ID %q, 순서 ID %q", source, v.RelativePath, v.OriginalAssetID, basis, v.Inspection.ID, d.OrderedOriginalAssetIDs[i])
				}
			}
			if tc.name == "mixed event" && (d.ProfileReference != "" || d.SourceRole == nil || d.SourceRole.Role != RoleMixed) {
				t.Fatalf("%s · 입력 %s: 혼합 역할과 원본별 6/20 Mbps 개별 5편, 폴더 공통 규격 없음 기대. 실제 %s, 폴더 역할 %s, 공통 규격 %s", source, tc.folder, observedOutput(d), roleStrength(d.SourceRole), profileLabel(d.ProfileReference))
			}
			if tc.want == sequence {
				timeline, err := BuildSourceTimeline("TIMELINE", 1, d)
				if err != nil || len(timeline.Markers) != 1 || timeline.Markers[0].AtMillis != first.duration || d.Inputs[0].OriginalAssetID != first.name {
					var positions []int64
					for _, marker := range timeline.Markers {
						positions = append(positions, marker.AtMillis)
					}
					t.Fatalf("%s · 입력 %s: 합본 첫 컷 %s, %d ms에 마커 1개 기대. 실제 첫 컷 %s, 마커 위치(ms) %v, 오류 %v", source, tc.folder, first.name, first.duration, d.Inputs[0].OriginalAssetID, positions, err)
				}
			}
		})
	}
}
