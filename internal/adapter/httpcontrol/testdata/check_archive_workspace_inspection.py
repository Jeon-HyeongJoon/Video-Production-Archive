import sys
from urllib.parse import urlsplit

from playwright.sync_api import expect, sync_playwright


base = sys.argv[1]
api = "/api/v1/"
run_id, job_id = "ARCHIVE-RUN-1", "JOB-INSPECTION"
selected = ["event-a", "event-b"]

with sync_playwright() as playwright:
    browser = playwright.chromium.launch()
    page = browser.new_page(viewport={"width": 1440, "height": 900}, reduced_motion="reduce")
    drive = page.request.get(base + api + "archive-intake", headers={"X-Archive-Inventory": "{}"}).json()["data"][0]
    rows = [{"folder": name, "video_count": count} for name, count in zip(selected, (2, 1))]
    inventory = rows + [{"folder": "outside-selection", "video_count": 8}]
    drive.update(discovered_folders=inventory, discovered_folder_count=3, discovered_file_count=11,
                 folders=rows, scope_is_inventory=False, archive_run_id=run_id, archive_run_state="STAGE_ONE_RUNNING")
    bootstrap = dict(drive, folders=None, scope_is_inventory=True, archive_run_id="", archive_run_state="")
    items = {"operation": "INSPECT_MEDIA", "total": 3, "completed": 0, "current": 1,
             "inspection_phase": "ORIGINAL_CHECK", "speech_required": 0, "speech_skipped": 0, "speech_review": 0}
    work = {"kind": "ARCHIVE_RUN", "work_id": run_id, "title": "현장 기록", "source_volume_id": drive["workspace_drive_id"],
            "state": "ACTIVE", "folder_count": 2, "video_count": 3, "effective_jobs": 1, "child_job_count": 1}
    job = {"job_id": job_id, "revision": 1, "template_name": "archive-intake-inspection", "current_step_id": "inspect",
           "target_title": "현장 원본 확인", "step_state": "RUNNING"}
    held = []
    late_bootstrap = []
    delay_bootstrap = False
    delay_full = False
    delay = True
    fail_host = True
    requests = []
    resources = [{"kind": "JOB", "work_id": name, "state": state, "title": name, "wait_reason": reason}
                 for name, state, reason in [("작업 A", "WAITING_RESOURCE", "MEMORY"), ("작업 B", "PAUSED", "")]]

    def handle(route):
        url = urlsplit(route.request.url)
        path = url.path.removeprefix(api)
        requests.append((route.request.method, path, url.query))
        if url.query == "view=folders":
            if delay_bootstrap:
                late_bootstrap.append(route)
                return
            route.fulfill(json={"data": [bootstrap]})
            return
        if (delay and path in ("archive-intake", "jobs", "work", "archivist-sessions")) or (delay_full and path == "archive-intake"):
            held.append(route)
            return
        if path == "archivist-hosts" and fail_host:
            route.fulfill(status=503)
            return
        if path == "archive-intake":
            data = [drive]
        elif path == "work":
            data = [work, *resources]
        elif path == "jobs":
            data = [job]
        elif path == "work/" + run_id:
            data = {"summary": work, "folder_ids": selected, "children": [{"role": "INSPECTION", "job": job}]}
        elif path == "jobs/" + job_id:
            data = {"summary": job, "steps": [{"id": "inspect", "state": "RUNNING", "items": job.get("items")}]}
        else:
            route.continue_()
            return
        route.fulfill(json={"data": data})

    page.route("**/api/v1/**", handle)
    page.add_init_script("""requestAnimationFrame(function firstFolder() {
        const row = document.querySelector('#drive-folders [data-folder-id="event-a"]');
        if (row && row.getBoundingClientRect().height > 0) window.firstFolderMs = performance.now();
        else requestAnimationFrame(firstFolder);
    })""")
    page.goto(base + "/#/drives/" + drive["workspace_drive_id"], wait_until="commit")
    page.wait_for_timeout(5400)  # Keep these requests outstanding across the next real poll.
    paint = page.evaluate("window.firstFolderMs")
    assert paint is not None, "No folder painted while work, jobs and full drive were held for 5.4 s and a host failed"
    assert {path for _, path, _ in requests} >= {"archive-intake", "jobs", "work", "archivist-sessions"}
    expect(page.locator('#drive-folders [data-folder-id="outside-selection"]')).to_be_visible()
    page.locator('#menu [data-menu="create"]').click()
    page.locator('#prep-drives [data-drive-id="VOLUME-1"]').click()
    expect(page.locator("#prep-folders [data-folder-id]")).to_have_count(3)
    expect(page.locator("#start-archive-run")).to_be_disabled()
    page.locator('#menu [data-menu="jobs"]').click()
    expect(page.locator(".idle-summary, #completed-jobs, #queued-jobs")).to_have_count(0)
    assert all(method == "GET" and "/files" not in path and "/media" not in path for method, path, _ in requests)
    delay = False
    for route in held:
        handle(route)
    page.evaluate("location.hash = '/jobs'")
    row = page.locator('#active-jobs .work-row[data-work-id="ARCHIVE-RUN-1"]')
    expect(row.locator(".work-scope")).to_contain_text("event-a 외 1개")
    expect(row).to_contain_text("원본 확인 · 진행 보고 대기")
    expect(page.locator("#queued-jobs")).to_contain_text("메모리 여유 대기")
    expect(page.locator("#queued-jobs")).to_contain_text("일시 정지")
    expect(page.locator("#attention-jobs .work-row")).to_have_count(0)
    row.click()
    expect(page.locator(".work-children .child-row")).to_have_count(2)
    expect(page.locator('.work-children [data-folder-id="outside-selection"]')).to_have_count(0)

    work["items"] = job["items"] = items
    fail_host = False
    page.evaluate("document.dispatchEvent(new Event('visibilitychange'))")
    expect(row).to_contain_text("원본 확인 · 원본 0/3개 완료")
    expect(row).to_contain_text("전사 대상 0 · 제외 0 · 검토 0")
    page.locator(".work-children .children-head a").click()
    expect(page.locator("#run-summary")).to_contain_text("원본 확인 · 원본 0/3개 완료")
    items.update(current=3, completed=2, inspection_phase="SPEECH_ASSESSMENT", speech_required=1, speech_skipped=0, speech_review=1)
    page.evaluate("document.dispatchEvent(new Event('visibilitychange'))")
    expect(page.locator("#run-summary")).to_contain_text("STT 필요 여부 판별 · 원본 2/3개 완료")
    expect(page.locator("#run-summary")).to_contain_text("전사 대상 1 · 제외 0 · 검토 1")
    page.locator("#run-children .child-link").click()
    expect(page.locator("#job-summary")).to_contain_text("event-a 외 1개")
    expect(page.locator('#job-steps [data-step="inspect"]')).to_contain_text("STT 필요 여부 판별 · 원본 2/3개 완료")
    expect(page.locator('#job-steps [data-step="inspect"]')).to_contain_text("전사 대상 1 · 제외 0 · 검토 1")
    items.update(completed=3, inspection_phase="FILE_COMPLETE", speech_skipped=1)
    page.evaluate("document.dispatchEvent(new Event('visibilitychange'))")
    expect(page.locator('#job-steps [data-step="inspect"]')).to_contain_text("원본 확인 완료 · 원본 3/3개 완료")
    expect(page.locator('#job-steps [data-step="inspect"]')).to_contain_text("전사 대상 1 · 제외 1 · 검토 1")

    # A direct run link can receive its inspection job before either drive
    # projection. Its fixed scope and neutral state come from this run.
    del work["items"], job["items"]
    work.update(video_count=0, video_count_unknown=True)
    held.clear()
    delay_bootstrap = delay_full = True
    page.goto(base + "/?cold-run=1#/runs/" + run_id, wait_until="commit")
    expect(page.locator("#run-summary [data-fact=state]")).to_have_text("처리 중")
    expect(page.locator("#run-summary")).to_contain_text("원본 확인 · 진행 보고 대기")
    expect(page.locator(".page-title .sub")).to_contain_text("event-a 외 1개 · 영상 미확정")
    expect(page.locator("#run-summary .meter")).to_have_count(0)
    # The full drive supersedes even a successful, older inventory that
    # lacks this run and revision.
    page.evaluate("location.hash = '/drives/VOLUME-1'")
    delay_full = False
    for route in held:
        handle(route)
    expect(page.locator('#view a[href="#/runs/ARCHIVE-RUN-1"]')).to_be_visible()
    assert late_bootstrap
    with page.expect_response(lambda response: response.url.endswith("?view=folders")):
        late_bootstrap[-1].fulfill(json={"data": []})
    page.evaluate("new Promise(r => requestAnimationFrame(() => requestAnimationFrame(r)))")
    expect(page.locator('#view a[href="#/runs/ARCHIVE-RUN-1"]')).to_be_visible()
    expect(page.locator('#drive-folders [data-folder-id="event-a"]')).to_be_visible()
    print(f"First inventory folder painted at {paint:.0f} ms while other projections were held for 5400 ms.")
    browser.close()
