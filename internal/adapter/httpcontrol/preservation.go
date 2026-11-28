package httpcontrol

import (
	"html/template"
	"net/http"

	"videoarchive/internal/core/security"
)

var commitPage = template.Must(template.New("preservation").Parse(`<!doctype html>
<html lang="ko"><head><meta charset="utf-8"><meta name="viewport" content="width=device-width, initial-scale=1"><title>아카이브 확정 승인</title><script defer src="/assets/js/preservation.js"></script></head>
<body><main><h1>아카이브 확정 승인</h1>
<dl><dt>패키지</dt><dd>{{.Spec.PackageID}} · 리비전 {{.Spec.Revision}}</dd>
<dt>결과 폴더</dt><dd>{{.Spec.Directory}}</dd>
<dt>주본 장치</dt><dd>{{.Spec.Primary}} · {{.Spec.PrimaryDevice}}</dd>
<dt>복제 장치</dt><dd>{{.Spec.Replica}} · {{.Spec.ReplicaDevice}} · {{.Spec.ReplicaRole}}</dd>
<dt>Manifest SHA-256</dt><dd>{{.Spec.Manifest}}</dd><dt>QC 출력</dt><dd>{{.Spec.QCID}} · {{.Spec.QCDigest}}</dd></dl>
{{if .Receipt}}<p>보존 완료 · 리비전 {{.CommittedRevision}}</p><p>확정 SHA-256 <code>{{.CommittedManifest}}</code></p>{{else if .Approval}}<p>승인됨 · 복제 및 확정 대기</p>{{else}}
<form id="approval" data-key="{{.Spec.Key}}"><label>승인 사유 <input name="reason" required maxlength="500"></label><button>이 리비전과 복제 대상 승인</button></form><p role="status"></p>{{end}}
</main></body></html>`))

func (h *Handler) preservationCard(w http.ResponseWriter, r *http.Request) {
	c, err := h.preservation.Card(r.PathValue("key"))
	if err != nil {
		writeError(w, http.StatusNotFound, "ARCHIVE_REVIEW_UNAVAILABLE")
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	_ = commitPage.Execute(w, c)
}
func (h *Handler) approvePreservation(w http.ResponseWriter, r *http.Request) {
	if !h.allowMutation(w, r) {
		return
	}
	var body struct {
		Reason string `json:"reason"`
	}
	if !decodeJSON(w, r, &body) {
		return
	}
	who, _ := r.Context().Value(principalContextKey{}).(security.Principal)
	c, err := h.preservation.Approve(r.PathValue("key"), body.Reason, who)
	if err != nil {
		writeError(w, http.StatusConflict, "ARCHIVE_APPROVAL_REJECTED")
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"approval_id": c.Approval.ID})
}
