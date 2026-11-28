// 작업 상세: every persisted Job has one addressable detail route. A folder's
// Job names the folder and the work it belongs to; a failed one offers a new
// work for that folder instead of a retry in place. Video facts load only
// when their panel opens.

import { html, useState } from "../lib.js";
import { label, stageSignal, stateSignal, finishedSteps, formatCount, formatPercent, shortTime, clockTime, dateOnly, mediaDuration, itemProgressText, inspectionPhaseText, mutation, newID } from "../core.js";
import {
  ui, mutationsLocked, refresh, jobOf, jobDetail, jobMedia, jobLane, workOf, workDetail, fixedWorkScopeText, workText, workTitle, linkedFolder, completion, folderProblem, isRunning, openNewWork, driveName,
} from "../store.js";
import { route, go } from "../router.js";
import { StatusIcon, Chevron, Swap, Meter, Fold, Crumbs, Fact, Empty, Skeleton, useLinger } from "../ui.js";
import { StatusLine, titleShared } from "./drive.js";

const LANE = { fault: ["실패", "fault"], decide: ["직접 확인 필요", "decide"], work: ["처리 중", "work"], resource: ["작업 PC 여유 대기", "idle"], paused: ["일시 정지", "idle"], queue: ["시작 대기", "idle"], done: ["완료", "done"] };

export function laneText(job) {
  const lane = jobLane(job) || "done";
  const work = workOf(job.job_id);
  if (lane === "fault" && work?.state === "FAILED") return workText(work);
  if (lane === "decide") return job.wait_reason ? `${label("wait", job.wait_reason)} 필요` : "직접 확인 필요";
  if (lane === "resource" && job.wait_reason) return `${label("wait", job.wait_reason)} 대기`;
  if (job.step_state === "CANCELLED") return "취소됨";
  return LANE[lane]?.[0] || label("step", job.step_state);
}

function mediaDate(value) {
  if (!value || String(value).startsWith("0001-01-01")) return "날짜 없음";
  const date = new Date(value);
  if (Number.isNaN(date.getTime())) return "날짜 없음";
  return dateOnly(date);
}



function mediaBytes(value) {
  if (!value) return "—";
  const units = ["B", "KB", "MB", "GB", "TB"];
  let amount = Number(value);
  let unit = 0;
  while (amount >= 1000 && unit < units.length - 1) { amount /= 1000; unit += 1; }
  return `${amount >= 100 || unit === 0 ? Math.round(amount) : amount.toFixed(1)} ${units[unit]}`;
}

function mediaRate(value) {
  if (!value) return "—";
  return value >= 1_000_000 ? `${(value / 1_000_000).toFixed(value >= 10_000_000 ? 1 : 2)} Mbps` : `${Math.round(value / 1000)} kbps`;
}

function SpeechEvidence({ item }) {
  const s = item.speech_assessment;
  if (!s) return html`<small>음성 판정 미기록</small>`;
  const decision = { TRANSCRIBE: "전사 대상", SKIP: "전사 제외", REVIEW: "확인 필요" }[s.decision] || s.decision;
  const seconds = (ms) => `${(ms / 1000).toLocaleString("ko-KR", { maximumFractionDigits: 3 })}초`;
  return html`<details class="speech-evidence">
    <summary>음성 판정 · ${decision}</summary>
    <div>사유 · ${s.reason}</div>
    <div>분석 · ${s.method}${s.model_sha256 ? html`<div>모델 SHA-256 · <code>${s.model_sha256}</code></div>` : null}</div>
    <div>분석 구간 ${formatCount(s.windows)}개 · ${seconds(s.analyzed_millis)} / 원본 ${seconds(item.duration_millis)}</div>
    <div>발화 ${seconds(s.speech_millis)} · 음악 ${seconds(s.music_millis)} · 군중 ${seconds(s.crowd_millis)}</div>
    <div>저장된 발화 구간 · ${formatCount(s.speech_range_count)}개</div>
    ${s.first_speech_millis != null ? html`<div>첫 발화 · ${seconds(s.first_speech_millis)}</div>` : null}
    ${s.stream_index >= 0 ? html`<div>오디오 스트림 · ${s.stream_index}</div>` : null}
  </details>`;
}

// MediaTable lists one Job's source videos: the person-facing date and name
// first, then length, size and technical facts.
export function MediaTable({ items }) {
  if (!items.length) return html`<${Empty} text="연결된 영상 정보 없음" />`;
  const showSpeech = items.some((item) => item.speech_assessment);
  return html`<div class="video-table" role="table">
    <div class="media-row media-head" role="row">${["원본", "길이 · 용량", "기술정보", "Profile"].map((text) => html`<span role="columnheader" key=${text}>${text}</span>`)}</div>
    ${items.map((item) => {
      const video = [item.container, item.video_codec, item.width && item.height ? `${item.width}×${item.height}` : "", mediaRate(item.video_bitrate_bps || item.bitrate_bps)].filter(Boolean).join(" · ") || "—";
      const audio = [item.audio_codec, item.audio_sample_rate_hz ? `${Math.round(item.audio_sample_rate_hz / 1000)} kHz` : "", item.audio_channels ? `${item.audio_channels}ch` : ""].filter(Boolean).join(" · ") || "—";
      return html`<div class="media-row video-row" role="row" key=${item.original_asset_id} data-asset-id=${item.original_asset_id}>
        <div class="media-origin"><b>${mediaDate(item.source_created_at)} · ${item.original_name || "이름 없음"}</b><small title=${item.relative_path || ""}>${item.relative_path || "—"}</small>${showSpeech ? html`<${SpeechEvidence} item=${item} />` : null}</div>
        <span><b class="num">${mediaDuration(item.duration_millis)}</b><small class="num">${mediaBytes(item.size_bytes)}</small></span>
        <span><b>${video}</b><small>${audio}</small></span>
        <span title=${item.profile_reference || ""}><span>${item.profile_reference || "—"}</span></span>
      </div>`;
    })}
  </div>`;
}

function MediaBody({ jobID }) {
  const answer = jobMedia(jobID);
  if (answer.value === undefined && !answer.error) return html`<${Skeleton} n=${2} cls="skel-result" />`;
  if (answer.error) return html`<${Empty} text="영상 정보 조회 실패" />`;
  return html`<${MediaTable} items=${answer.value} />`;
}

function MediaPanel({ jobID }) {
  const [open, setOpen] = useState(false);
  const shown = useLinger(open);
  return html`<section class="panel" id="job-media" aria-label="영상 정보" data-open=${open ? "true" : "false"}>
    <div class="panel-toolbar"><b>영상 정보</b>
      <button type="button" class="text-btn media-toggle" aria-expanded=${open ? "true" : "false"} onClick=${() => setOpen(!open)}>${open ? "접기" : "펼치기"}<${Chevron} /></button></div>
    <${Fold} open=${open}>${shown ? html`<${MediaBody} jobID=${jobID} />` : null}<//>
  </section>`;
}

function ResultPanel({ found }) {
  if (!found) return null;
  const { item, drive } = found;
  const href = `#/runs/${encodeURIComponent(item.archive_run_id)}?result=${encodeURIComponent(item.archive_package_id)}`;
  return html`<section class="panel job-result" id="job-result" aria-label="저장된 결과" data-package-id=${item.archive_package_id}>
    <div class="panel-toolbar"><b>저장된 결과</b><b class="archive-badge" data-state=${item.archive_state}>${item.archive_state === "COMMITTED" ? "보존 완료" : "저장 완료"}</b>
      <a class="btn btn-sm archive-result-link" href=${href} data-shared="row">저장 결과 보기</a></div>
    <div class="facts">
      <${Fact} label="결과 영상" value=${item.archive_video_file_name || item.archive_package_id} />
      <${Fact} label="원본 폴더" value=${item.folder} />
      <${Fact} label="처리 방식" value=${label("disposition", item.disposition)} />
      <${Fact} label="원본 → 결과" value=${`${formatCount(item.source_video_count)} → 1`} />
      <${Fact} label="완료" value=${shortTime(item.completed_at)} />
      <${Fact} label="저장 위치" value=${item.archive_storage_id} />
      <${Fact} label="결과 폴더" value=${item.archive_relative_path || "—"} />
      <${Fact} label="원본 드라이브" value=${driveName(drive)} />
    </div>
  </section>`;
}

// ProblemAction is the one next step a folder's problem asks for here.
function ProblemAction({ linked }) {
  if (!linked) return null;
  const problem = folderProblem(linked.folder);
  if (problem?.kind === "hold") {
    return html`<a class="btn" href=${`#/drives/${encodeURIComponent(linked.drive.workspace_drive_id)}?folder=${encodeURIComponent(linked.folder.folder)}`}>처리 방법 선택</a>`;
  }
  if (problem?.kind !== "fault") return null;
  const redo = () => {
    openNewWork(linked.drive.workspace_drive_id, [linked.folder.folder], linked.drive.archive_storage_id || "");
    go("#/create");
  };
  return html`<button type="button" class="btn" data-action="redo" disabled=${isRunning(linked.drive) || mutationsLocked.value} title=${isRunning(linked.drive) ? "현재 작업이 끝나면 다시 처리할 수 있음" : ""} onClick=${redo}>이 폴더 다시 처리</button>`;
}

function stepLine(step) {
  return [
    step.state === "WAITING" && step.wait_reason ? `WAITING · ${step.wait_reason}` : step.state,
    formatPercent(Math.round((step.progress || 0) * 100)), step.worker_id, step.error_class,
  ].filter(Boolean).join(" · ");
}

function FailureEvidence({ items }) {
  if (!items?.length) return null;
  const available = items.filter((item) => item.process_log?.state === "AVAILABLE" || item.qc_failure?.checks?.length).length;
  return html`<details class="step-evidence failure-evidence"><summary>실패 근거 <span class="num">${items.length}</span> · 상세 ${available}</summary>
    <ol>${items.map((evidence) => {
      const processLog = evidence.process_log || {};
      const state = processLog.state || "LEGACY_UNRESOLVABLE";
      const detail = state === "AVAILABLE" ? (processLog.sanitized_tail || "상세 없음") : "기록되지 않음";
      return html`<li key=${evidence.evidence_id} data-log-state=${state}>
        <time>${clockTime(evidence.observed_at, true)}</time><span><b>${evidence.evidence_id}</b> · ${evidence.operation || "—"} · ${evidence.process_exit_code ?? "종료 코드 없음"} · ${state}
          ${evidence.summary ? html`<small>${evidence.cause_code} · ${evidence.summary}</small>` : null}
          ${evidence.qc_failure ? html`<small>${evidence.qc_failure.target_artifact_id}</small><ul>${evidence.qc_failure.checks.map((c) => html`<li key=${c.kind}>${c.kind} · 기대 ${c.expected} · 실측 ${c.actual}</li>`)}</ul>` : html`<code class="failure-tail">${detail}</code>`}${processLog.reference ? html`<small>${processLog.reference}</small>` : null}</span>
      </li>`;
    })}</ol>
  </details>`;
}

function ObservedIntervals({ step }) {
  const rows = step.observed_intervals || [];
  if (!rows.length) return step.state === "FAILED" && !step.failure_evidence?.length
    ? html`<small class="step-evidence">실패 원인과 시도별 시각이 기록되지 않았습니다.</small>` : null;
  return html`<details class="step-evidence"><summary>대기·실행 이력</summary>
    <ol>${rows.map((row) => html`<li key=${row.evidence_id}>
      <time>${clockTime(row.observed_at, true)}</time><span>${label("step", row.state)}
      ${row.wait_reason && label("wait", row.wait_reason)}
      ${row.event === "StepRetryScheduled" && " · 재시도 대기"}
      ${row.fencing_token ? ` · 실행 토큰 ${row.fencing_token}` : ""}
      ${row.elapsed_millis != null ? ` · ${(row.elapsed_millis / 1000).toLocaleString("ko-KR")}초` : ""}
      ${row.cause_code && html`<small>${row.cause_code}</small>`}
      ${row.verification_references?.map((ref) => html`<small key=${ref}>${ref}</small>`)}</span>
    </li>`)}</ol></details>`;
}

function progressEvidenceLine(evidence) {
  const update = evidence.update || {};
  if (update.operation === "INSPECT_MEDIA" && update.inspection_phase) {
    return `${inspectionPhaseText(update.inspection_phase)} · 원본 ${update.input_index}/${update.input_count}`;
  }
  if (["CHECKING_INPUTS", "EXECUTING", "CHECKING_OUTPUTS"].includes(update.status)) return label("progress", update.status);
  const input = update.input_index ? `입력 ${update.input_index}/${update.input_count} · ` : "";
  if (update.status === "OUTPUT_POSITION") return `${input}출력 위치 ${mediaDuration(update.output_millis)}`;
  const percent = update.process_percent ? ` · 엔진 ${update.process_percent}%` : "";
  const chunk = update.chunk_index ? `${update.chunk_index}/${update.chunk_count}` : `${update.chunk_count || 0}개 계획`;
  const range = update.chunk_index && update.source_end_millis > update.source_start_millis
    ? `${update.source_start_millis ? mediaDuration(update.source_start_millis) : "0:00"}–${mediaDuration(update.source_end_millis)}`
    : `전체 ${mediaDuration(update.source_end_millis)}`;
  return `${input}${chunk} · ${range} · ${label("progress", update.status)}${percent}`;
}

function ProgressEvidence({ items, omitted }) {
  if (!items?.length) return null;
  return html`<details class="step-evidence progress-evidence"><summary>실행 근거 <span class="num">${items.length}</span></summary>
    ${omitted ? html`<small>이전 ${omitted}건은 이벤트 원장에 보관</small>` : null}
    <ol>${items.map((evidence) => html`<li key=${evidence.evidence_id}>
      <time>${clockTime(evidence.update?.worker_observed_at || evidence.observed_at, true)}</time><span>${progressEvidenceLine(evidence)}</span>
    </li>`)}</ol>
  </details>`;
}

export function JobScreen({ id }) {
  const job = jobOf(id);
  const answer = jobDetail(id);
  const detail = answer.value?.summary?.job_id === id ? answer.value : null;
  const summary = detail?.summary || job;
  const [pending, setPending] = useState(false);
  if (!summary) {
    return answer.value === undefined && !answer.error
      ? html`<div class="boot-view"><span class="skel boot-title"></span><span class="skel-card boot-card"></span></div>`
      : [html`<div key="head" class="page-head"><div class="page-title"><h1>작업</h1></div></div>`, html`<${Empty} key="empty" text="작업을 찾을 수 없음" />`];
  }
  const lane = jobLane(summary) || "done";
  const linked = linkedFolder(id);
  const runID = summary.template_name === "archive-intake-inspection" && route.value.query.get("run");
  const parent = runID ? workDetail(runID).value : null;
  const inspectionRun = parent?.children?.some((child) => child.role === "INSPECTION" && child.job.job_id === id) ? parent.summary : null;
  const steps = detail?.steps || [];
  const timeline = detail?.timeline || [];
  const cancellable = !finishedSteps.has(summary.step_state);
  const confirming = ui.cancelConfirm.value === id;
  const title = summary.target_title || summary.job_id;
  const cancel = async () => {
    setPending(true);
    try {
      await mutation(`/api/v1/jobs/${encodeURIComponent(summary.job_id)}/cancel`, {
        command_id: newID("COMMAND"), idempotency_key: newID("CANCEL"), reason: "담당자 취소", expected_revision: summary.revision,
      });
      ui.cancelConfirm.value = "";
      ui.status.value = `${summary.job_id} 취소 요청`;
      await refresh();
    } catch (error) {
      ui.status.value = error.message;
    } finally {
      setPending(false);
    }
  };
  const crumbs = [["작업", "#/jobs"]];
  if (linked?.drive.archive_run_id) crumbs.push([driveName(linked.drive), `#/runs/${encodeURIComponent(linked.drive.archive_run_id)}`]);
  if (inspectionRun) crumbs.push([workTitle(inspectionRun), `#/runs/${encodeURIComponent(runID)}`]);
  crumbs.push([title]);
  return [
    html`<${Crumbs} key="crumbs" items=${crumbs} />`,
    html`<div key="head" class="page-head">
      <div class="detail-title">
        <h1 id="job-title" class=${titleShared(route.value.full) ? "shared" : null}>${title}</h1>
        <span class="state job-head-state" data-signal=${LANE[lane]?.[1]} title=${summary.step_state}><${StatusIcon} kind=${LANE[lane]?.[1] || stateSignal(summary.step_state)} /><${Swap} text=${laneText(summary)} /></span>
      </div>
      <div class="page-actions">
        <${ProblemAction} linked=${linked} />
        ${cancellable && !confirming ? html`<button type="button" class="btn danger" id="cancel-job" data-action="cancel" disabled=${mutationsLocked.value} onClick=${() => { ui.cancelConfirm.value = id; }}>작업 취소…</button>` : null}
      </div>
    </div>`,
    html`<${Fold} key="confirm" open=${confirming}>
      <div class="confirm"><span>작업 취소 확인 · 대기 중인 단계는 바로 취소하고, 실행 중인 단계는 정리한 뒤 취소합니다</span>
        <button type="button" class="btn danger-solid" id="cancel-job-confirm" data-action="cancel-confirm" disabled=${pending || mutationsLocked.value} onClick=${cancel}>${pending ? "요청 보냄…" : "취소 확정"}</button>
        <button type="button" class="btn" onClick=${() => { ui.cancelConfirm.value = ""; }}>돌아가기</button>
      </div>
    <//>`,
    html`<${StatusLine} key="status" />`,
    html`<${ResultPanel} key="result" found=${completion(id)} />`,
    html`<section key="facts" class="panel" id="job-summary" aria-label="작업 정보"><div class="panel-toolbar"><b>작업 정보</b></div><div class="facts">
      <${Fact} label="작업 ID" value=${html`<span class="faint-id">${summary.job_id}</span>`} />
      <${Fact} label="작업 유형" value=${html`${label("template", summary.template_name)} <span class="faint-id">${summary.template_name}</span>`} />
      <${Fact} label="리비전" value=${`r${summary.revision}`} />
      <${Fact} label="작업 PC" value=${summary.worker_id || "배정 없음"} />
      <${Fact} label="현재 단계" value=${label("stage", summary.current_step_id)} />
      <${Fact} label="최근" value=${shortTime(summary.last_event_at)} />
      <${Fact} label=${inspectionRun ? "선택한 폴더" : "원본 위치"} value=${inspectionRun ? fixedWorkScopeText(inspectionRun) : linked ? `${driveName(linked.drive)} / ${linked.folder.folder}` : "—"} />
    </div></section>`,
    html`<section key="steps" class="panel" id="job-steps" aria-label="처리 과정">
      <div class="panel-toolbar"><b>처리 과정</b><span class="muted num">${steps.length}</span></div>
      <ol class="step-list">
        ${steps.length ? steps.map((step) => {
          const signal = stageSignal({ state: step.state, wait_reason: step.wait_reason });
          const kind = step.state === "COMPLETED" ? "done" : signal;
          return html`<li class="step-item" key=${step.id} data-step=${step.id} data-signal=${signal} data-state=${kind}>
            <${StatusIcon} kind=${kind} /><span><b>${label("stage", step.id)}</b><small class="stage-state">${stepLine(step)}</small>${step.items && html`<small class="item-progress">${itemProgressText(step.items)}</small>`}</span>
            ${step.state === "RUNNING" ? html`<${Meter} value=${step.progress || 0} label="진행" />` : html`<span></span>`}
            <${ProgressEvidence} items=${step.progress_evidence || []} omitted=${step.progress_history_omitted} />
            <${ObservedIntervals} step=${step} />
            <${FailureEvidence} items=${step.failure_evidence || []} />
          </li>`;
        }) : html`<${Empty} text=${answer.error ? "상세 조회 실패" : answer.value === undefined ? "불러오는 중" : "단계 없음"} />`}
      </ol>
    </section>`,
    timeline.length ? html`<section key="timeline" class="panel" id="job-timeline" aria-label="기록">
      <div class="panel-toolbar"><b>기록</b><span class="muted num">${timeline.length}</span></div>
      <ol class="timeline">${timeline.map((item, index) => html`<li key=${index} data-kind=${item.kind}><time>${clockTime(item.occurred_at, true)}</time><${StatusIcon} kind="done" /><span><b>${item.kind}</b> ${item.summary || item.reference || "—"}</span></li>`)}</ol>
    </section>` : null,
    html`<${MediaPanel} key="media" jobID=${summary.job_id} />`,
  ];
}
