package organization

import (
	"fmt"
	"path"
	"strings"

	"videoarchive/internal/core/vocabulary"
)

// RenderSelection records a target, independent of the measured source bitrate.
// The enclosing input links this decision to its checksum and MediaInspection.
type RenderSelection struct {
	Role             string `json:"role"`
	ProfileReference string `json:"profile_reference"`
	Basis            string `json:"basis"`
}

const RoleMixed = "MIXED_SOURCE_AND_RECORDING"

func conflictingCaptureRoles(folderSource, folderRecording, fileSource, fileRecording bool) bool {
	return (folderSource || fileSource) && (folderRecording || fileRecording)
}

// applyRoleProfiles is reached after checking noise, pinned listing conflicts,
// editorial context and position/channel evidence. No partial folder is dispatched.
func applyRoleProfiles(d *OrganizationDecision, rules *ClassificationRules, positionVerified bool) {
	folder := folderKey(d.Folder)
	role := *d.SourceRole
	source := rules.vj.match(folder)
	recording := rules.recordingClue(folder)
	fixed := fixedCamera.MatchString(folder) || strings.Contains("/"+folder+"/", "/aja/")
	capture := rules.captureClue(folder)
	t := rules.thresholds
	unknown := func() { d.HoldReasons = []vocabulary.OrganizationHoldReason{vocabulary.OrganizationHoldSourceRole} }
	if role.Role == RoleEditorial || role.Role == RoleProxy || (source != "" && (recording != "" || fixed)) {
		unknown()
		return
	}
	for _, segment := range strings.Split(folder, "/") {
		if strings.HasPrefix(segment, "영상_") || segment == "디렉터리 완전한 파일" {
			unknown()
			return
		}
	}
	selections := make([]RenderSelection, len(d.Inputs))
	allCuts, allRecordings := true, true
	for i, input := range d.Inputs {
		name := strings.ToLower(path.Base(input.RelativePath))
		fileSource := rules.vj.match(name)
		fileRecording := rules.recordingClue(name)
		video := primaryVideo(input.Inspection)
		if video == nil || video.Width <= 0 || video.Height <= 0 || rules.hold.match(name) != "" ||
			conflictingCaptureRoles(source != "", recording != "" || positionVerified, fileSource != "", fileRecording != "") {
			unknown()
			return
		}
		short := input.Inspection.DurationMillis <= t.ShortClipMaxMS
		assigned, basis := "", ""
		switch {
		case positionVerified:
			assigned, basis = RoleRecording, "행사 안에서 대조된 위치별 녹화 채널"
		case fixed && role.Strength != roleExplicit:
			// A fixed camera label alone does not establish its channel.
		case recording != "" || fileRecording != "":
			assigned, basis = RoleRecording, explicitRoleBasis("녹화", recording, fileRecording)
		case source != "" || fileSource != "":
			assigned, basis = RoleSource, explicitRoleBasis("VJ", source, fileSource)
		case capture != "" && short && rules.lostFilename.match(name) == "":
			assigned, basis = RoleSource, fmt.Sprintf("촬영 폴더 단서 %q, 원본 파일명, 검사 길이 %d ms (상한 %d ms)", capture, input.Inspection.DurationMillis, t.ShortClipMaxMS)
		case (capture != "" || role.Role == RoleSource) && input.MetadataHint == ShortCameraHint:
			assigned, basis = RoleSource, fmt.Sprintf("촬영 경로·카메라 단서, 검사값 %d ms · %d×%d · 영상 %d bps (상한 %d ms, 최소 %d×%d · %d bps)", input.Inspection.DurationMillis, video.Width, video.Height, video.BitRate, t.ShortClipMaxMS, t.CameraMinWidthPX, t.CameraMinHeightPX, t.CameraMinVideoBPS)
		case capture != "" && input.Inspection.DurationMillis >= t.LongRecordingMinMS && len(input.Inspection.AudioStreams) > 0:
			assigned, basis = RoleRecording, fmt.Sprintf("촬영 폴더 단서 %q, 유음 영상 %d ms (하한 %d ms)", capture, input.Inspection.DurationMillis, t.LongRecordingMinMS)
		}
		if assigned == "" {
			unknown()
			return
		}
		target := rules.render.RecordingKbps
		if assigned == RoleSource {
			target = rules.render.VJKbps
		}
		selections[i] = RenderSelection{Role: assigned, ProfileReference: mustOrganizationProfile(target).Reference(), Basis: basis}
		allCuts = allCuts && assigned == RoleSource
		allRecordings = allRecordings && assigned == RoleRecording
	}
	for i := range d.Inputs {
		d.Inputs[i].RenderSelection = &selections[i]
	}
	d.Disposition = vocabulary.OrganizationRenderRecordings
	d.Actions = []Action{ActionRender, ActionOrganize}
	folderRole := RoleMixed
	if allCuts || allRecordings {
		folderRole = selections[0].Role
		d.ProfileReference = selections[0].ProfileReference
	}
	d.SourceRole = &SourceRoleEvidence{Role: folderRole, Strength: roleExplicit, Basis: "원본별 폴더·파일명과 검사 기록으로 렌더 규격 결정"}
	if allCuts && rules.render.VJMode == "individual" {
		d.DecisionBasis = append(d.DecisionBasis, "render.vj_mode=individual: VJ 컷을 원본별로 보존")
	}
	if allCuts && rules.render.VJMode == "merge_verified" && len(d.Inputs) >= t.SequenceMinFiles && allShort(d.Inputs, t.ShortClipMaxMS) {
		ordered, status := orderNumberedSequence(d.Inputs)
		if status == sequenceOrdered && technicallyCompatible(ordered) {
			d.Inputs = ordered
			for i := range ordered {
				d.OrderedOriginalAssetIDs[i] = ordered[i].OriginalAssetID
			}
			d.Disposition = vocabulary.OrganizationCompileSourceSequence
			d.Actions = []Action{ActionSequence, ActionOrganize}
			d.DecisionBasis = append(d.DecisionBasis, "연속 컷 번호와 호환된 스트림 규격")
		} else {
			d.DecisionBasis = append(d.DecisionBasis, "합본 순서 또는 스트림 호환성 미확인, VJ 컷별 보존")
		}
	}
	d.DecisionBasis = append(d.DecisionBasis, d.SourceRole.Basis)
}

func explicitRoleBasis(role, folderClue, fileClue string) string {
	if fileClue != "" {
		return fmt.Sprintf("파일명 %s 단서 %q와 원본 영상 검사", role, fileClue)
	}
	return fmt.Sprintf("폴더 %s 단서 %q와 원본 영상 검사", role, folderClue)
}
