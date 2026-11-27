import sys

from playwright.sync_api import expect, sync_playwright


RUN_ID = "ARCHIVE-RUN-FAILURE-EVIDENCE"


def work_list(route):
    response = route.fetch()
    payload = response.json()
    payload["data"].append({
        "work_id": RUN_ID,
        "kind": "ARCHIVE_RUN",
        "state": "FAILED",
        "created_at": "2026-11-01T09:00:00Z",
        "last_event_at": "2026-11-01T09:10:00Z",
        "worker_id": "WORKER-1",
        "source_volume_id": "VOLUME-1",
        "source_storage_id": "source-main",
        "archive_storage_id": "archive-main",
        "folder_count": 1,
        "video_count": 2,
        "child_job_count": 2,
        "progress": 1,
    })
    route.fulfill(response=response, json=payload)


def work_detail(route):
    route.fulfill(json={"data": {
        "summary": {
            "work_id": RUN_ID,
            "kind": "ARCHIVE_RUN",
            "state": "FAILED",
            "created_at": "2026-11-01T09:00:00Z",
            "last_event_at": "2026-11-01T09:10:00Z",
            "worker_id": "WORKER-1",
            "source_volume_id": "VOLUME-1",
            "source_storage_id": "source-main",
            "archive_storage_id": "archive-main",
            "folder_count": 1,
            "video_count": 2,
            "child_job_count": 2,
            "progress": 1,
        },
        "folder_ids": ["broken"],
        "children": [],
        "completed_work": [],
        "failures": [{
            "job_id": "JOB-BROKEN-EVIDENCE",
            "folder": "broken",
            "step_id": "qc",
            "error_class": "QC_CONTENT_MISMATCH",
            "log_reference": "worker://qc-failed",
        }, {
            "job_id": "STT-BROKEN-EVIDENCE", "folder": "recording", "step_id": "transcript",
            "error_class": "STEP_EXECUTION_FAILED", "cause_code": "WHISPER_OUTPUT_INVALID",
        }],
    }})


with sync_playwright() as playwright:
    browser = playwright.chromium.launch(headless=True)
    page = browser.new_page(viewport={"width": 1440, "height": 900}, locale="ko-KR")
    page.route("**/api/v1/work", work_list)
    page.route(f"**/api/v1/work/{RUN_ID}", work_detail)
    page.goto(sys.argv[1] + f"/#/runs/{RUN_ID}", wait_until="networkidle")

    failures = page.locator("#run-failures")
    expect(failures).to_be_visible()
    expect(page.locator('#run-summary [data-fact="state"]')).to_have_text("실패")
    expect(page.locator("#run-summary .progress-fact")).to_contain_text("100%")
    expect(failures).to_contain_text("실패 기록 2")
    transcript = failures.locator('.failure-record[href="#/jobs/STT-BROKEN-EVIDENCE"]')
    expect(transcript).to_contain_text("음성을 텍스트로 변환 · 전사 결과 검증 실패 · STEP_EXECUTION_FAILED · WHISPER_OUTPUT_INVALID")
    expect(failures.locator('.failure-record[href="#/jobs/JOB-BROKEN-EVIDENCE"]')).not_to_contain_text("WHISPER_OUTPUT_INVALID")
    expect(failures).to_contain_text("broken")
    expect(failures).to_contain_text("QC_CONTENT_MISMATCH")
    expect(failures.locator(".failure-reference")).to_be_hidden()
    failures.get_by_text("로그 참조", exact=True).click()
    expect(failures.locator(".failure-reference")).to_have_text("worker://qc-failed")
    expect(failures.locator('.failure-record[href="#/jobs/JOB-BROKEN-EVIDENCE"]')).to_be_visible()
    expect(page.locator("#run-children .child-work")).to_have_count(0)
    browser.close()
