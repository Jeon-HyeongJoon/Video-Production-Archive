// 작업: one row per work a person requested. An archive work names its
// event or source drive and when it was asked for; the work ID stays faint
// because nobody tells works apart by it. A row opens into its folders, or a
// Template Job's steps. Running work stays on top, queued work in its own
// list, work that needs a person below, and finished work folded at the end.

import { html, useEffect, useState, useComputed, batch } from "../lib.js";
import { label, stageSignal, formatCount, videoCount, formatBytes, itemProgressText, shortTime, dayTime, mutation, newID } from "../core.js";
import {
  ui, store, mutationsLocked, refresh, allWork, allDrives, workLane, workTitle, workScopeText, workText, workKind, workIssues, workDrive, workDetail, inspectionPending,
  jobDetail, jobLane, jobOf, driveView, folderKey, folderState, folderProblem, folderProgress, driveName, isRunning, archiveCandidates,
  folderDiscoveryReady, folderDiscoveryText, startBlocker, archiveCapacityEstimate, openNewWork, prepareDrive, bindSelection, syncDraft, setDraft, resetRunIntent,
} from "../store.js";
import { route, go, shared } from "../router.js";
import { StatusIcon, Glyph, GLYPH, Chevron, Swap, Meter, Fold, IssueTags, Empty, Skeleton, useLinger, cssName } from "../ui.js";
import { laneText } from "./job.js";

const LANES = [
  ["work", "active-jobs", "진행 중", "진행 중인 작업 없음"],
  ["queue", "queued-jobs", "시작 대기", "시작을 기다리는 작업 없음"],
  ["attention", "attention-jobs", "직접 확인할 항목", "직접 확인할 작업 없음"],
  ["done", "completed-jobs", "완료된 작업", "완료된 작업 없음"],
];
const IN_LANE = { work: ["work"], queue: ["queue", "resource", "paused"], attention: ["fault", "decide"], done: ["done"] };
const TEMPLATES = [["occasion-recording", "행사 기록"], ["vj-compilation", "VJ 모음"], ["final-edit", "최종 편집"], ["large-file-intake", "대용량 입고"]];
const CHILDREN_SHOWN = 60;

const time = (value) => new Date(value || 0).getTime();
const laneItems = (lane) => {
  const items = allWork.value.filter((work) => IN_LANE[lane].includes(workLane(work)));
  return lane === "done" ? items.sort((left, right) => time(right.last_event_at) - time(left.last_event_at)) : items.sort((left, right) => time(right.created_at) - time(left.created_at));
};

export function JobsScreen() {
  const idle = !allWork.value.some((item) => ["work", ...IN_LANE.queue].includes(workLane(item)));
  const lanes = idle ? LANES.slice(2) : LANES;
  return [
    html`<div key="head" class="page-head">
      <div class="page-title"><h1 id="jobs-title">작업 관리</h1></div>
    </div>`,
    html`<div key="cols" class=${`job-cols with-chev${idle ? " idle-cols" : ""}`} aria-hidden="true"><span>작업</span><span>상태</span><span>진행</span><span>추가</span><span></span></div>`,
    ...lanes.map(([lane, id, title, empty]) => html`<${Lane} key=${lane} lane=${lane} id=${id} title=${title} empty=${empty} compact=${idle} />`),
    idle && html`<div key="idle" class="idle-summary" aria-label="작업 대기열"><${StatusIcon} kind="idle" />진행 중 0 · 시작 대기 0</div>`,
  ];
}

export function NewWorkScreen() {
  const draft = ui.newWork.value;
  useEffect(() => {
    if (!ui.newWork.peek()) openNewWork();
  }, []);
  return [
    html`<div key="head" class="page-head"><div class="page-title"><h1 id="create-title">작업 생성</h1></div></div>`,
    draft ? html`<${NewWork} key="new" draft=${draft} />` : html`<${Skeleton} key="loading" n=${2} cls="skel-child" />`,
  ];
}

function Lane({ lane, id, title, empty, compact }) {
  const items = laneItems(lane);
  if (lane === "queue" && items.some((item) => ["WAITING_RESOURCE", "PAUSED"].includes(item.state))) title = "대기·일시 정지";
  if (lane === "done" && items.some((work) => work.state !== "COMPLETED")) title = "작업 이력";
  const foldable = lane === "attention" || lane === "done";
  const open = foldable ? ui.lanes.value[lane] : true;
  const toggle = () => { ui.lanes.value = { ...ui.lanes.peek(), [lane]: !open }; };
  return html`<section class="lane" id=${id} data-open=${open ? "true" : "false"} aria-label=${title}>
    <div class="lane-head vt" style=${`--vtn:lane-${lane}`}>
      ${foldable
        ? html`<button type="button" class="lane-toggle" aria-expanded=${open ? "true" : "false"} onClick=${toggle}><${Chevron} /><span class="lane-title">${title}</span>${" "}<span class="num">${items.length}</span></button>`
        : html`<h2 class="section-title"><span class="lane-title">${title}</span>${" "}<span class="num">${items.length}</span></h2>`}
    </div>
    <${Fold} open=${open}>
      <div class="lane-rows">
        ${items.length ? items.map((work) => html`<${WorkBlock} key=${work.work_id} work=${work} meter=${lane === "work"} compact=${compact} />`) : html`<${Empty} text=${empty} />`}
      </div>
    <//>
  </section>`;
}

function WorkBlock({ work, meter, compact }) {
  const open = useComputed(() => ui.expanded.value.has(work.work_id)).value;
  const shown = useLinger(open);
  const run = work.kind === "ARCHIVE_RUN";
  const href = run ? `#/runs/${encodeURIComponent(work.work_id)}` : `#/jobs/${encodeURIComponent(work.work_id)}`;
  const isShared = useComputed(() => shared.value?.key === href && shared.value.src === "row" && route.value.full !== href).value;
  const job = run ? null : jobOf(work.work_id);
  const toggle = () => {
    const next = new Set(ui.expanded.peek());
    if (!next.delete(work.work_id)) next.add(work.work_id);
    ui.expanded.value = next;
  };
  const issues = run ? workIssues(work) : {};
  const scope = run ? workScopeText(work) : "";
  const shortScope = work.title ? scope : scope.split("/").pop();
  const progress = itemProgressText(work.items);
  const inspection = inspectionPending(work);
  const information = [meter && work.effective_jobs > 0 && `하위 작업 ${work.completed_jobs || 0}/${work.effective_jobs}개 완료`,
    (meter || inspection) && progress, inspection && !progress && "원본 확인 · 진행 보고 대기"].filter(Boolean).join(" · ");
  const pct = Math.round((work.progress || 0) * 100);
  return html`<div class="work-block vt" style=${`--vtn:work-${cssName(work.work_id)}`} data-work-id=${work.work_id}>
    <button type="button" class=${`job-row work-row${compact ? " idle-row" : ""}`} aria-expanded=${open ? "true" : "false"} data-work-id=${work.work_id} data-kind=${work.kind} data-lane=${workLane(work)}
      title=${[work.work_id, run ? workScopeText(work) : "", `Worker ${work.worker_id || "배정 없음"}`].join("\n")} onClick=${toggle}>
      <span class="job-name">
        <b class=${isShared ? "shared" : null}>${workTitle(work)}</b>
        <small class="work-scope">${run ? (compact ? shortScope : scope) : `템플릿 작업 · ${label("template", job?.template_name)}`} ${(!compact || open) && html`<i class="faint-id">${work.work_id}</i>`}</small>
        ${work.transcript_review_recommended && html`<small>자막·텍스트 확인 권장</small>`}
        ${information && html`<small class="item-progress">${information}</small>`}
      </span>
      <span class="state"><${StatusIcon} kind=${workKind(work)} /><${Swap} cls="job-state" text=${compact && workLane(work) === "fault" && issues.fault > 1 ? `실패 · ${issues.fault} 폴더` : workText(work)} />${run ? html`<${IssueTags} fault=${compact && work.state === "FAILED" ? 0 : issues.fault} decide=${issues.decide} cls="row-issue" />` : null}</span>
      <span class="job-progress">${meter ? html`<${Meter} value=${work.progress || 0} label=${`진행 ${pct}%`} />` : null}</span>
      <span class="job-time" title=${shortTime(work.created_at)}>${dayTime(work.created_at)}</span>
      <${Chevron} />
    </button>
    <${Fold} open=${open}>${shown ? (run ? html`<${WorkFolders} work=${work} href=${href} />` : html`<${TemplateSteps} work=${work} href=${href} />`) : null}<//>
  </div>`;
}

// An opened archive work shows its first folders; a folder handed over to a
// newer work of the same drive says where it went.
function WorkFolders({ work, href }) {
  const current = workDrive(work);
  const answer = current ? null : workDetail(work.work_id);
  const names = current ? current.scope : answer?.value?.folder_ids || null;
  const children = new Map((answer?.value?.children || []).filter((child) => child.folder).map((child) => [child.folder, child.job]));
  const latest = driveView(work.source_volume_id);
  const newer = latest && latest.archive_run_id && latest.archive_run_id !== work.work_id ? new Set(latest.scope) : null;
  const total = work.folder_count || names?.length || 0;
  let running = 0;
  let queued = 0;
  let failed = 0;
  let attention = 0;
  let done = 0;
  for (const folder of current?.folders || []) {
    const state = folderState(folder);
    if (state.signal === "fault") failed += 1;
    else if (state.signal === "decide") attention += 1;
    else if (state.signal === "work") running += 1;
    else if (state.waiting || state.word === "시작 대기") queued += 1;
    else if (state.signal === "done") done += 1;
  }
  const moved = newer && names ? names.filter((name) => newer.has(name)).length : 0;
  const counts = current && !inspectionPending(work) ? `폴더 ${formatCount(total)} · 진행 ${running} · 대기 ${formatCount(queued)} · 끝남 ${formatCount(done)}${failed ? ` · 실패 ${formatCount(failed)}` : ""}${attention ? ` · 직접 확인 ${formatCount(attention)}` : ""}` : `폴더 ${formatCount(total)} · 영상 ${videoCount(work)}`;
  return html`<div class="work-children">
    <div class="children-head">
      <span>${counts}${moved ? ` · 새 작업으로 넘김 ${moved}` : ""}</span>
      <a class="text-btn" href=${href} data-shared="row">작업 보기<${Glyph} d=${GLYPH.next} /></a>
    </div>
    <div class="child-list">
      ${names ? names.slice(0, CHILDREN_SHOWN).map((name) => html`<${ChildFolder} key=${name} work=${work} current=${current} name=${name}
        job=${children.get(name)} movedTo=${newer?.has(name) ? latest.archive_run_id : ""} />`)
        : html`<${Skeleton} n=${Math.min(total || 1, 6)} cls="skel-child" />`}
    </div>
    ${names && names.length > CHILDREN_SHOWN ? html`<span class="more">외 ${formatCount(names.length - CHILDREN_SHOWN)}개 · 작업 화면에서 모두 보기</span>` : null}
  </div>`;
}

function ChildFolder({ work, current, name, job, movedTo }) {
  if (movedTo) {
    return html`<a class="child-row" href=${`#/runs/${encodeURIComponent(movedTo)}`} data-folder-id=${name}>
      <b>${name}</b><span class="state"><${StatusIcon} kind="idle" />새 작업으로 넘김</span><span><i class="faint-id">${movedTo}</i></span><span></span>
    </a>`;
  }
  const folder = current ? store.folders.get(folderKey(current.workspace_drive_id, name))?.value : null;
  if (folder) {
    const problem = folderProblem(folder);
    const state = folderState(folder);
    const signal = problem?.signal || (folder.archive_state ? "done" : state.signal);
    const word = problem?.word || (folder.archive_state ? (folder.archive_state === "COMMITTED" ? "보존 완료" : "저장 완료") : state.word);
    const href = folder.job_id ? `#/jobs/${encodeURIComponent(folder.job_id)}` : `#/drives/${encodeURIComponent(current.workspace_drive_id)}?folder=${encodeURIComponent(name)}`;
    return html`<a class="child-row" href=${href} data-shared="child" data-folder-id=${name} data-job-id=${folder.job_id || null}>
      <b>${name}</b>
      <span class="state"><${StatusIcon} kind=${signal} /><${Swap} text=${word} /></span>
      <span>${state.signal === "work" && !problem ? html`<${Meter} value=${folderProgress(folder)} label="진행" />` : null}</span>
      <span class="job-time">${folder.video_count_unknown ? "영상 수 미확정" : `${videoCount(folder)} 영상`}</span>
    </a>`;
  }
  const lane = jobLane(job) || "done";
  return html`<a class="child-row" href=${job ? `#/jobs/${encodeURIComponent(job.job_id)}` : `#/runs/${encodeURIComponent(work.work_id)}`} data-folder-id=${name} data-job-id=${job?.job_id || null}>
    <b>${name}</b>
    <span class="state">${job ? html`<${StatusIcon} kind=${{ done: "done", fault: "fault", work: "work", decide: "decide" }[lane] || "idle"} />${laneText(job)}` : html`<span class="muted">고정 범위</span>`}</span>
    <span></span>
    <span class="job-time">${job ? dayTime(job.last_event_at) : ""}</span>
  </a>`;
}

function TemplateSteps({ work, href }) {
  const answer = jobDetail(work.work_id);
  const steps = answer.value?.steps || null;
  return html`<div class="work-children">
    <div class="children-head"><span>처리 과정 ${steps ? steps.length : "—"}</span><a class="text-btn" href=${href} data-shared="row">작업 보기<${Glyph} d=${GLYPH.next} /></a></div>
    ${steps ? html`<ol class="child-steps">
      ${steps.map((step) => {
        const kind = stageSignal(step);
        return html`<li class="stage-row" key=${step.id}><${StatusIcon} kind=${kind} /><b>${label("stage", step.id)}</b><span class="muted">${step.state === "WAITING" && step.wait_reason ? `${label("wait", step.wait_reason)} 대기` : label("step", step.state)} · ${Math.round((step.progress || 0) * 100)}%</span></li>`;
      })}
    </ol>` : html`<${Skeleton} n=${2} cls="skel-child" />`}
  </div>`;
}

// ─── New work ───────────────────────────────────────────────────────────────

function NewWork({ draft }) {
  const head = html`<div class="new-work-head">
    <b>새 작업</b>
    <div class="seg plain-seg job-kind" id="new-work-kind" role="group" aria-label="작업 종류">
      ${[["ARCHIVE", "영상 정리·보관"], ["TEMPLATE", "기타 작업"]].map(([kind, text]) => html`<button type="button" key=${kind} data-kind=${kind} aria-pressed=${draft.kind === kind ? "true" : "false"}
        onClick=${() => setDraft({ kind, error: "" })}>${text}</button>`)}
    </div>
  </div>`;
  return html`<section class="new-work" id="new-job" aria-label="새 작업">${head}${draft.kind === "ARCHIVE" ? html`<${ArchiveScope} draft=${draft} />` : html`<${TemplateForm} draft=${draft} />`}</section>`;
}

function TemplateForm({ draft }) {
  const ready = draft.title.trim() && !draft.pending;
  const submit = async (event) => {
    event.preventDefault();
    if (!ready) return;
    const jobID = newID("JOB");
    setDraft({ pending: true, error: "" });
    try {
      await mutation("/api/v1/jobs", {
        job_id: jobID, command_id: newID("COMMAND"), idempotency_key: `${jobID}:create`,
        reason: "작업 화면에서 추가", template_name: draft.template, target_title: draft.title.trim(), expected_revision: 0,
      });
      ui.newWork.value = null;
      await refresh();
      go(`#/jobs/${encodeURIComponent(jobID)}`);
    } catch (error) {
      setDraft({ pending: false, error: error.message });
    }
  };
  return html`<form id="new-job-form" onSubmit=${submit}>
    <div class="form-grid">
      <label class="field"><span>작업 이름</span><input id="new-job-title" name="target_title" required autocomplete="off" value=${draft.title}
        onInput=${(event) => setDraft({ title: event.currentTarget.value })} placeholder="예: 11월 행사 하이라이트" /></label>
      <label class="field"><span>작업 유형</span><select id="new-job-template" name="template_name" value=${draft.template} onChange=${(event) => setDraft({ template: event.currentTarget.value })}>
        ${TEMPLATES.map(([value, text]) => html`<option key=${value} value=${value}>${text}</option>`)}</select></label>
    </div>
    <div class="new-work-foot">
      ${draft.error ? html`<span class="summary" id="new-job-status" role="status">${draft.error}</span>` : null}
      <button type="button" class="btn" disabled=${draft.pending} onClick=${() => { ui.newWork.value = null; go("#/jobs"); }}>취소</button>
      <button type="submit" class="btn primary" id="new-job-submit" data-action="create" disabled=${!ready || mutationsLocked.value}>${draft.pending ? "추가 중…" : "작업 추가"}</button>
    </div>
  </form>`;
}

function ArchiveScope({ draft }) {
  const available = allDrives.value.filter((item) => item.connection_state === "CONNECTED" && !isRunning(item));
  const current = draft.driveID ? driveView(draft.driveID) : null;
  const locked = mutationsLocked.value;
  useEffect(() => {
    if (!current || !ui.newWork.peek()) return;
    const next = syncDraft(current, ui.newWork.peek());
    if (next.selectionDeferred && !locked) bindSelection(current);
  }, [current, draft, locked]);
  const chooseDrive = (id) => { setDraft({ error: "" }); prepareDrive(id); };
  const drives = html`<div class="chooser-col" id="prep-drives" aria-label="가져올 드라이브">
    <div class="chooser-head"><span>가져올 드라이브</span><span class="chooser-value">${current ? driveName(current) : "선택 없음"}</span></div>
    ${available.length ? available.map((item) => html`<button type="button" class="option" key=${item.workspace_drive_id} data-drive-id=${item.workspace_drive_id}
      aria-pressed=${draft.driveID === item.workspace_drive_id ? "true" : "false"} onClick=${() => chooseDrive(item.workspace_drive_id)}>
      <b>${driveName(item)}</b><small>${item.worker_id} · ${folderDiscoveryText(item)}</small></button>`) : html`<p class="chooser-empty">연결된 드라이브 없음</p>`}
  </div>`;
  if (!current) {
    return html`<div class="chooser archive-create" id="archive-create">${drives}<div class="chooser-col chooser-hint"><p class="chooser-empty">드라이브를 고르세요</p></div></div>
      ${draft.error ? html`<div class="new-work-foot"><span class="summary" id="new-job-status" role="status">${draft.error}</span></div>` : null}`;
  }
  const ready = folderDiscoveryReady(current);
  const folders = current.inventoryFolders.length ? current.inventoryFolders : current.folders;
  const picked = draft.folders;
  const selected = folders.filter((folder) => picked.has(folder.folder));
  const candidates = archiveCandidates(current);
  const archive = candidates.find((storage) => storage.storage_id === draft.archiveID);
  const videos = selected.reduce((sum, folder) => sum + (folder.video_count || 0), 0);
  const bytes = selected.reduce((sum, folder) => sum + (folder.estimated_output_bytes || 0), 0);
  const blocker = startBlocker(current, draft, selected);
  const heading = ready ? `탐색 r${current.folder_discovery_revision} · ${folders.length}` : folderDiscoveryText(current);
  const pick = (names) => batch(() => { setDraft({ folders: new Set(names) }); resetRunIntent(); });
  const toggle = (name) => {
    const next = new Set(picked);
    if (!next.delete(name)) next.add(name);
    pick(next);
  };
  const start = async () => {
    if (draft.starting || blocker) return;
    setDraft({ starting: true, error: "" });
    try {
      const result = await mutation("/api/v1/archive-intake/runs", {
        archive_run_id: draft.archiveRunID, idempotency_key: draft.archiveRunKey, session_id: draft.intakeSessionID,
        source_volume_id: current.source_volume_id, expected_candidate_revision: current.candidate_revision || current.input_revision,
        archive_storage_id: draft.archiveID, input_revision: current.folder_discovery_revision || current.input_revision,
        folder_ids: [...picked].sort(),
      });
      ui.newWork.value = null;
      refresh();
      go(`#/runs/${encodeURIComponent(result.archive_run_id)}`);
    } catch (error) {
      setDraft({ starting: false, error: error.message });
    }
  };
  return html`<div class="chooser archive-create" id="archive-create">
      ${drives}
      <div class="chooser-stack" id="archive-scope">
        <div class="chooser-col" id="prep-archives" aria-label="저장할 위치">
          <div class="chooser-head"><span>저장할 위치</span><span class="chooser-value">${draft.archiveID || "선택 없음"}</span></div>
          ${candidates.length ? candidates.map((storage) => html`<button type="button" class="option" key=${storage.storage_id} data-storage-id=${storage.storage_id} data-access-kind=${storage.access_kind || ""}
            aria-pressed=${storage.storage_id === draft.archiveID ? "true" : "false"} disabled=${!storage.accessible}
            onClick=${() => batch(() => { setDraft({ archiveID: draft.archiveID === storage.storage_id ? "" : storage.storage_id }); resetRunIntent(); })}>
            <b>${storage.label || storage.storage_id}</b>
            <small>${label("storageRole", storage.role)} · ${label("storageAccess", storage.access_kind)} · ${storage.accessible ? `여유 ${formatBytes(storage.free_bytes)} / ${formatBytes(storage.capacity_bytes)}` : "연결 필요"}</small>
          </button>`) : html`<p class="chooser-empty">후보 없음</p>`}
        </div>
        <div class="chooser-col folder-picks" id="prep-folders" aria-label="처리할 폴더">
          <div class="chooser-head"><span>처리할 폴더</span><span class="chooser-value num">${heading}</span></div>
          <label class="pick all folder-pick folder-all"><input type="checkbox" id="select-all" aria-label="전체 선택" disabled=${!ready}
            checked=${ready && folders.length > 0 && selected.length === folders.length} indeterminate=${selected.length > 0 && selected.length < folders.length}
            onChange=${(event) => pick(event.currentTarget.checked ? folders.map((folder) => folder.folder) : [])} /><span>전체</span><small class="num">${selected.length} / ${folders.length}</small></label>
          ${folders.length ? folders.map((folder) => html`<label class="pick folder-pick" key=${folder.folder} data-folder-id=${folder.folder}>
            <input type="checkbox" aria-label=${`${folder.folder} 선택`} disabled=${!ready} checked=${picked.has(folder.folder)} onChange=${() => toggle(folder.folder)} />
            <span class="folder-pick-name">${folderProblem(folder)?.kind === "fault" ? html`<${StatusIcon} kind="fault" /> ` : null}${folder.folder}</span>
            <small class="num">${formatCount(folder.video_count)} 영상 · ${formatBytes(folder.estimated_output_bytes)}</small>
          </label>`) : html`<p class="chooser-empty">${current.folder_discovery_state === "SCANNING" ? "검색 중" : current.folder_discovery_state === "FAILED" ? "검색 실패" : "폴더 없음"}</p>`}
        </div>
      </div>
    </div>
    <${ExpectedResults} selected=${selected} archive=${archive} drive=${current} />
    <div class="new-work-foot start-bar">
      <span class="summary num" id="selection-summary">${selected.length} 폴더 · ${formatCount(videos)} 영상 · ${formatBytes(bytes)}</span>
      <span class="start-reason" id="start-reason">${draft.error || blocker}</span>
      <button type="button" class="btn" disabled=${draft.starting} onClick=${() => { ui.newWork.value = null; go("#/jobs"); }}>취소</button>
      <button type="button" class="btn primary" id="start-archive-run" data-action="create" disabled=${Boolean(blocker) || draft.starting || mutationsLocked.value} onClick=${start}>${draft.starting ? "추가 중…" : "작업 추가"}</button>
    </div>`;
}

function ResultDirectory({ directory, video, occasion }) {
  if (occasion) {
    const stem = video.replace(/\.mp4$/, "");
    return html`<li class="result-directory"><b>${directory}/</b>
      <ul class="path-tree"><li><code>${video}</code></li>
        <li class="sidecars">${stem}.json · event.json</li>
        <li class="sidecars">${stem}.srt <small>자막 생성 후</small></li>
      </ul></li>`;
  }
  return html`<li class="result-directory"><b>${directory}/</b>
    <ul class="path-tree"><li><code>${video}</code></li>
      <li class="sidecars">video-info.csv · .archive-package.json</li>
      <li class="sidecars">subtitle.srt · transcript.txt <small>자막 생성 후</small></li>
    </ul></li>`;
}

function FolderPreview({ folder, drive, separate }) {
  const preview = folder.expected_result;
  const [result, setResult] = useState(null);
  const [limit, setLimit] = useState(3);
  const [retry, setRetry] = useState(0);
  const individual = (separate || preview?.minimum_result_count > 1) && preview?.maximum_result_count > 1;
  const query = new URLSearchParams({ folder: folder.folder, scope: "inventory", layout: "individual",
    revision: drive.folder_discovery_revision, run: drive.archive_run_id || "" });
  const url = individual ? `/api/v1/archive-intake/${encodeURIComponent(drive.workspace_drive_id)}/files?${query}` : "";
  useEffect(() => {
    if (!url) return;
    const controller = new AbortController();
    (async () => {
      try {
        const response = await fetch(url, { signal: controller.signal });
        if (!response.ok) throw new Error();
        const { data } = await response.json();
        if (!controller.signal.aborted) setResult({ url, files: data });
      } catch {
        if (!controller.signal.aborted) setResult({ url, error: true });
      }
    })();
    return () => controller.abort();
  }, [url, retry]);
  if (!preview) return html`<div class="expected-result-row"><small>${folder.folder} · 저장 경로 미정</small></div>`;
  const loaded = result?.url === url ? result : null;
  const first = individual
    ? { directory: preview.first_individual_directory_pattern, video: preview.first_individual_video_file_name }
    : { directory: preview.combined_directory_pattern, video: preview.combined_video_file_name };
  const entries = loaded?.files?.length ? loaded.files : [first];
  return html`<div class="expected-result-row" data-folder-id=${folder.folder}>
    <small class="expected-source">원본 · ${folder.folder}</small>
    <ul class="path-tree">${entries.slice(0, limit).map((entry, i) => html`<${ResultDirectory} key=${i} ...${entry} occasion=${Boolean(folder.event_preview)} />`)}</ul>
    ${entries.length > limit && html`<button type="button" class="text-btn" onClick=${() => setLimit(limit + 20)}>결과 폴더 더 보기 · ${formatCount(entries.length - limit)}개</button>`}
    ${individual && !loaded && html`<small>개별 폴더 조회 중</small>`}
    ${individual && loaded?.error && html`<button type="button" class="text-btn" onClick=${() => setRetry(retry + 1)}>개별 경로 다시 조회</button>`}
    ${individual && loaded?.files && loaded.files.length < preview.maximum_result_count && html`<small>이름 미확인 ${formatCount(preview.maximum_result_count - loaded.files.length)}개</small>`}
  </div>`;
}

function ExpectedResults({ selected, archive, drive }) {
  const [mode, setMode] = useState(null);
  const [limit, setLimit] = useState(4);
  if (!selected.length) return null;
  const plans = selected.flatMap(f => f.expected_result ? [f.expected_result] : []);
  const minimum = plans.reduce((sum, p) => sum + p.minimum_result_count, 0);
  const maximum = plans.reduce((sum, p) => sum + p.maximum_result_count, 0);
  const separate = mode ? mode === "individual" : selected.every(f => f.source_role?.role === "RECORDING");
  const { estimated, reserve, required } = archiveCapacityEstimate(selected);
  return html`<section class="expected-results" id="expected-results" aria-label="목적지 폴더 구조">
    <div class="expected-results-head"><b>목적지 폴더 구조</b><small>검사 후 확정 · 보류 시 생성 안 함</small></div>
    ${maximum > minimum && html`<div class="preview-options" role="group" aria-label="예상 저장 방식">
      ${[["combined", "합본일 때"], ["individual", "개별 영상일 때"]].map(([value, text]) => html`<button type="button" class="btn" key=${value} aria-pressed=${separate === (value === "individual")} onClick=${() => setMode(value)}>${text}</button>`)}
    </div>`}
    <div class="preview-root"><b>${archive?.label || archive?.storage_id || "저장 위치 선택 전"}/</b>
      ${plans.length > 0 && html`<small>${minimum === maximum ? formatCount(minimum) : `${formatCount(minimum)}~${formatCount(maximum)}`}개 ${selected.some(f => f.event_preview) ? "결과 영상" : "결과 폴더"}</small>`}</div>
    <div class="expected-result-list">${selected.slice(0, limit).map(folder => html`<${FolderPreview} key=${folder.folder} folder=${folder} drive=${drive} separate=${separate} />`)}
      ${selected.length > limit && html`<button type="button" class="text-btn" onClick=${() => setLimit(limit + 12)}>선택한 원본 더 보기 · ${formatCount(selected.length - limit)}개</button>`}
      <div class="catalog-node"><code>archive-catalog.csv</code> <small>목적지 전체 목록</small></div>
    </div>
    ${selected.some(f => !f.event_preview) && html`<small class="preview-note">XXXXXXXXXXXX · 보관 시 확정되는 식별자</small>`}
    ${archive && html`<div class="expected-capacity num">
      <span>예상 ${formatBytes(estimated)}</span><span>안전 여유 ${formatBytes(reserve)}</span><span>필요 ${formatBytes(required)}</span><span>현재 여유 ${formatBytes(archive.free_bytes)}</span>
    </div>`}
  </section>`;
}
