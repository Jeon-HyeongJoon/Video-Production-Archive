import sys

from playwright.sync_api import expect, sync_playwright


with sync_playwright() as playwright:
    browser = playwright.chromium.launch()
    page = browser.new_page(viewport={"width": 1440, "height": 900}, color_scheme="light", locale="ko-KR")
    page.goto(sys.argv[1] + "/#/drives/VOLUME-1", wait_until="networkidle")

    # The run stays completed while the review recommendation asks for a person.
    expect(page.locator('#drive-overview [data-fact="state"]')).to_have_attribute("data-phase", "done")
    expect(page.locator('#drive-overview [data-fact="state"]')).to_contain_text("완료")
    ready = page.locator('#drive-folders .folder-row[data-folder-id="ready"]')
    expect(ready).to_have_attribute("data-signal", "decide")
    expect(ready.locator(".status-text")).to_have_text("자막·텍스트 확인 권장")
    review = page.locator('#drive-problems .problem-panel[data-folder-id="ready"][data-kind="review"]')
    expect(review).to_contain_text("자막·텍스트 확인 권장")
    review.locator(".problem-head").click()
    quality = review.locator(".transcript-quality")
    expect(quality).to_contain_text("TRANSCRIPT-ASSET-READY")
    expect(quality).to_contain_text("음성 인식 구간이 김 · 인식된 글자가 적음")
    expect(quality).to_contain_text("19.1초 · 1구간 · 9자")
    expect(page.locator("#alert-count")).to_have_text("6")
    page.locator("#alert-button").click()
    expect(page.locator('#alert-panel .alert-item[data-kind="review"]')).to_contain_text("자막·텍스트 확인 권장")
    # The same volume has since selected another run. Look up the old record
    # by its own work and transcript IDs; the current drive has different data.
    healthy = "ARCHIVE-RUN-CONTROL"
    historical = "ARCHIVE-RUN-WITH-REVIEW"
    summary = {"kind": "ARCHIVE_RUN", "state": "COMPLETED", "progress": 1,
               "source_volume_id": "VOLUME-1", "folder_count": 1, "child_job_count": 1}
    def work_list(route):
        response = route.fetch()
        payload = response.json()
        payload["data"].extend([dict(summary, work_id=healthy),
                                dict(summary, work_id=historical, transcript_review_recommended=True)])
        route.fulfill(response=response, json=payload)

    def work_detail(route):
        ident = route.request.url.rsplit("/", 1)[-1]
        child = {"folder": "previous", "role": "TRANSCRIPTION", "job": {
            "job_id": "stt-" + ident, "step_state": "COMPLETED", "progress": 1}}
        if ident == historical:
            child["transcript_reviews"] = [dict(transcript_id="TEXT-HISTORICAL", state="REVIEW_RECOMMENDED",
                reasons=["SEGMENT_TOO_LONG", "LOW_TEXT_DENSITY"], duration_millis=182816,
                segment_count=7, text_character_count=54)]
        route.fulfill(json={"data": {"summary": dict(summary, work_id=ident), "folder_ids": ["previous"],
                                     "children": [child], "completed_work": [], "failures": []}})

    page.route("**/api/v1/work", work_list)
    for ident in (historical, healthy):
        page.route("**/api/v1/work/" + ident, work_detail)
    page.goto(sys.argv[1] + "/#/jobs", wait_until="networkidle")
    page.locator("#completed-jobs .lane-toggle").click()
    for ident in (historical, healthy):
        row = page.locator(f'#completed-jobs .work-row[data-work-id="{ident}"]')
        expect(row.locator(".job-state")).to_contain_text("완료")
        expect(row.get_by_text("자막·텍스트 확인 권장")).to_have_count(int(ident == historical))
    for ident in (historical, healthy):
        page.goto(sys.argv[1] + "/#/runs/" + ident, wait_until="networkidle")
        expect(page.locator("#run-children")).to_contain_text("previous")
        expect(page.locator('#run-summary [data-fact="state"]')).to_contain_text("완료")
        expect(page.locator("#run-summary .progress-fact")).to_contain_text("100%")
        review = page.locator("#run-transcript-reviews")
        if ident == historical:
            expect(review.get_by_role("heading")).to_have_text("자막·텍스트 확인 권장")
            review.locator("summary", has_text="previous").click()
            expect(review.locator(".quality")).to_have_attribute("data-transcript-id", "TEXT-HISTORICAL")
            expect(review.locator(".reasons")).to_have_text("음성 인식 구간이 김 · 인식된 글자가 적음")
            expect(review.locator(".metrics")).to_have_text("182.8초 · 7구간 · 54자")
        else:
            expect(review).to_have_count(0)
    browser.close()
