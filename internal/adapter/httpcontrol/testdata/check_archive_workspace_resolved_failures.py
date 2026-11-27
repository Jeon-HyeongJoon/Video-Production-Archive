import sys

from playwright.sync_api import expect, sync_playwright


CURRENT = "ARCHIVE-RUN-1"
JOB = "JOB-RUNNING"
UNRESOLVED = "ARCHIVE-RUN-OLD-UNRESOLVED"
RESOLVED = "ARCHIVE-RUN-OLD-RESOLVED"
NEW = "ARCHIVE-RUN-NEW-FAILURE"


def project(page, endpoint, update):
    def handle(route):
        response = route.fetch()
        payload = response.json()
        update(payload["data"])
        route.fulfill(response=response, json=payload)
    page.route("**/api/v1/" + endpoint, handle)


def row(page, section, work_id):
    return page.locator(f'#{section} .work-row[data-work-id="{work_id}"]')


def alert(page, key):
    return page.locator(f'#alert-panel [data-key="{key}"]')


def open_history(page, work_id):
    history = page.locator("#completed-jobs .lane-toggle")
    if history.get_attribute("aria-expanded") != "true":
        history.click()
    work = row(page, "completed-jobs", work_id)
    expect(work.locator(".job-state")).to_have_text("실패 확인됨")
    expect(work.locator(".state .sicon").first).to_have_attribute("data-kind", "fault")
    work.click()
    work.locator("..").get_by_role("link", name="작업 보기").click()


def check(page, base):
    confirmed = False

    def works(rows):
        # Use the compact layout where several failed folders get a count.
        rows[:] = [work for work in rows if work["work_id"] != "JOB-QUEUED"]
        current = next(w for w in rows if w["work_id"] == CURRENT)
        current.update(state="FAILED", failure_acknowledged=confirmed)
        next(w for w in rows if w["work_id"] == JOB).update(state="FAILED", failure_acknowledged=confirmed)
        older = dict(current, source_volume_id="VOLUME-2", source_storage_id="source-review",
                     created_at="2026-10-27T09:00:00Z", last_event_at="2026-10-27T09:05:00Z")
        older.pop("failure_acknowledged")
        rows.extend([dict(older, work_id=UNRESOLVED),
                     dict(older, work_id=RESOLVED, replacement_work_id="ARCHIVE-RUN-2")])
        if confirmed:
            rows.append(dict(older, work_id=NEW))
            rows.append(dict(work_id="JOB-NEW", kind="JOB", state="FAILED", title="별도 작업"))

    def drives(rows):
        drive = next(d for d in rows if d["archive_run_id"] == CURRENT)
        broken = next(f for f in drive["folders"] if f["folder"] == "broken")
        intro = next(f for f in drive["folders"] if f["folder"] == "intro")
        intro["stages"][-1]["state"] = "FAILED"
        # The stored transcripts from run 78f include one long segment and one pass.
        passed = dict(transcript_id="TRANSCRIPT-PASSED", state="PASSED", reasons=[],
                      duration_millis=16160, segment_count=3, text_character_count=58)
        broken["transcript_qualities"] = [
            dict(transcript_id="TRANSCRIPT-LONG", state="REVIEW_RECOMMENDED", reasons=["SEGMENT_TOO_LONG"],
                 duration_millis=3516100, segment_count=1010, text_character_count=14054),
            passed,
        ]
        intro["transcript_qualities"] = [dict(passed, transcript_id="TRANSCRIPT-INTRO")]
        if confirmed:
            next(d for d in rows if d["workspace_drive_id"] == "VOLUME-2")["archive_run_id"] = NEW

    def jobs(rows):
        next(j for j in rows if j["job_id"] == JOB)["step_state"] = "FAILED"

    def run_detail(detail):
        detail["summary"].update(state="FAILED", failure_acknowledged=confirmed)
        detail["failures"] = [dict(job_id="JOB-BROKEN", folder="broken", step_id="render",
                                   error_class="RENDER_FAILED", log_reference="worker://render-failed")]

    def job_detail(detail):
        detail["summary"]["step_state"] = "FAILED"
        next(s for s in detail["steps"] if s["id"] == "render").update(state="FAILED", error_class="STEP_EXECUTION_FAILED")

    project(page, "work", works)
    project(page, "archive-intake", drives)
    project(page, "jobs", jobs)
    project(page, f"work/{CURRENT}", run_detail)
    project(page, f"jobs/{JOB}", job_detail)
    def replaced_detail(route):
        route.fulfill(json={"data": {"summary": {"work_id": RESOLVED, "kind": "ARCHIVE_RUN", "state": "FAILED",
                                                "replacement_work_id": "ARCHIVE-RUN-2", "source_volume_id": "VOLUME-2"},
                                     "folder_ids": ["previous"], "children": [], "completed_work": [],
                                     "failures": [{"job_id": "previous-job", "folder": "previous",
                                                   "step_id": "render", "error_class": "RENDER_FAILED"}]}})

    page.route("**/api/v1/work/" + RESOLVED, replaced_detail)
    page.goto(base + "/#/jobs", wait_until="networkidle")

    expect(row(page, "attention-jobs", CURRENT).locator(".job-state")).to_have_text("실패 · 2 폴더")
    expect(row(page, "attention-jobs", JOB)).to_be_visible()
    expect(row(page, "attention-jobs", UNRESOLVED)).to_be_visible()
    page.locator("#alert-button").click()
    dismissed = ["fault:VOLUME-1:broken", "fault:VOLUME-1:intro", f"job:{JOB}"]
    retained = ["hold:VOLUME-1:hold", f"work:{UNRESOLVED}"]
    for key in dismissed + retained:
        expect(alert(page, key)).to_be_visible()
    expect(alert(page, f"work:{CURRENT}")).to_have_count(0)
    review_alert = alert(page, "review:VOLUME-1:broken")
    review_before = review_alert.count()

    # The Archivist confirms both failures as another drive and Job report new ones.
    confirmed = True
    page.evaluate("document.dispatchEvent(new Event('visibilitychange'))")
    expect(row(page, "attention-jobs", NEW)).to_be_visible()
    for key in retained:
        expect(alert(page, key)).to_be_visible()
    residual = [key for key in dismissed if alert(page, key).count()]
    actionable = [work for work in (CURRENT, JOB) if row(page, "attention-jobs", work).count()]
    assert not (residual or actionable), f"acknowledged alerts={residual}, attention rows={actionable}"
    expect(alert(page, f"work:{CURRENT}")).to_have_count(0)
    # These new work summaries have no corresponding failed folder or live Job row.
    expect(alert(page, f"work:{NEW}")).to_be_visible()
    expect(alert(page, "job:JOB-NEW")).to_be_visible()
    expect(row(page, "attention-jobs", "JOB-NEW")).to_be_visible()
    expect(row(page, "attention-jobs", "JOB-REVIEW")).to_be_visible()
    for work_id in (CURRENT, JOB, RESOLVED, UNRESOLVED, NEW):
        expect(page.locator(f'#tree [data-work-id="{work_id}"]')).to_have_count(0)
    expect(row(page, "attention-jobs", UNRESOLVED)).to_be_visible()
    expect(row(page, "attention-jobs", RESOLVED)).to_have_count(0)
    expect(alert(page, f"work:{RESOLVED}")).to_have_count(0)
    assert (review_before, review_alert.count()) == (1, 1), (
        f"same-folder quality alerts before/after acknowledgement: {review_before}/{review_alert.count()}")
    expect(alert(page, "review:VOLUME-1:intro")).to_have_count(0)
    review_alert.click()
    panel = page.locator('#drive-problems [data-folder-id="broken"][data-kind="review"]')
    expect(panel).to_have_attribute("data-open", "true")
    quality = panel.locator(".transcript-quality .quality")
    expect(quality).to_have_count(1)
    expect(quality).to_have_attribute("data-transcript-id", "TRANSCRIPT-LONG")
    expect(quality.locator(".reasons")).to_have_text("음성 인식 구간이 김")
    expect(quality.locator(".metrics")).to_have_text("3516.1초 · 1,010구간 · 14,054자")
    expect(page.locator('#drive-problems [data-kind="fault"]')).to_have_count(0)
    page.goto(base + "/#/jobs", wait_until="networkidle")

    expect(page.locator("#completed-jobs")).to_have_attribute("aria-label", "작업 이력")
    page.locator("#completed-jobs .lane-toggle").click()
    handed_off = row(page, "completed-jobs", RESOLVED)
    expect(handed_off.locator(".job-state")).to_have_text("실패 · 새 작업으로 넘김")
    expect(handed_off.locator(".state .sicon").first).to_have_attribute("data-kind", "fault")
    handed_off.click()
    handed_off.locator("..").get_by_role("link", name="작업 보기").click()
    expect(page.locator('#run-summary [data-fact="state"]')).to_have_text("실패 · 새 작업으로 넘김")
    expect(page.locator('#run-summary [data-fact="state"] .sicon')).to_have_attribute("data-kind", "fault")
    expect(page.locator("#run-failures").get_by_role("link", name="새 작업으로 넘김")).to_have_attribute("href", "#/runs/ARCHIVE-RUN-2")
    page.goto(base + "/#/jobs", wait_until="networkidle")
    open_history(page, CURRENT)
    expect(page).to_have_url(base + f"/#/runs/{CURRENT}")
    expect(page.locator('#run-summary [data-fact="state"]')).to_have_text("실패 확인됨")
    failures = page.locator("#run-failures")
    expect(failures.get_by_role("link")).to_have_attribute("href", "#/jobs/JOB-BROKEN")
    expect(failures.get_by_role("link")).to_contain_text("RENDER_FAILED")
    failures.get_by_text("로그 참조", exact=True).click()
    expect(failures.locator(".failure-reference")).to_have_text("worker://render-failed")
    output = page.locator('#run-results [data-package-id="VP-20261030-SOURCE"]')
    expect(output.locator(".result-name b")).to_have_text("source.mp4")
    expect(output.locator(".archive-relative-path")).to_contain_text("VP-20261030-SOURCE/revisions/000001")

    page.goto(base + "/#/jobs", wait_until="networkidle")
    page.reload(wait_until="networkidle")
    open_history(page, JOB)
    expect(page).to_have_url(base + f"/#/jobs/{JOB}")
    expect(page.locator(".job-head-state")).to_have_text("실패 확인됨")
    step = page.locator('#job-steps [data-step="render"]')
    expect(step).to_have_attribute("data-state", "fault")
    expect(step.locator(".stage-state")).to_contain_text("STEP_EXECUTION_FAILED")
    step.locator(".failure-evidence > summary").click()
    expect(step.locator(".failure-tail").first).to_have_text("unsupported codec profile")


with sync_playwright() as playwright:
    browser = playwright.chromium.launch(headless=True)
    page = browser.new_page(viewport={"width": 1440, "height": 900}, locale="ko-KR")
    check(page, sys.argv[1])
    browser.close()
