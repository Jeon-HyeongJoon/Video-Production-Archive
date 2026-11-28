import sys

from playwright.sync_api import expect, sync_playwright


with sync_playwright() as playwright:
    browser = playwright.chromium.launch(headless=True)
    page = browser.new_page(viewport={"width": 1440, "height": 960}, locale="ko-KR", timezone_id="Asia/Seoul")
    base_url = sys.argv[1]
    media_requests = []
    page.on("request", lambda request: media_requests.append(request.url) if request.url.endswith("/api/v1/jobs/JOB-SOURCE/media") else None)

    page.goto(base_url + "/#/runs/ARCHIVE-RUN-1", wait_until="networkidle")
    disclosure = page.locator('#run-children .child-work[data-job-id="JOB-SOURCE"]')
    expect(disclosure).to_have_attribute("data-open", "false")
    expect(disclosure.locator(".video-row")).to_have_count(0)
    assert media_requests == [], f"video information loaded before expansion: {media_requests}"

    disclosure.locator(".child-recent").click()
    expect(disclosure).to_have_attribute("data-open", "true")
    expect(disclosure.locator(".video-row")).to_have_count(2)
    first = disclosure.locator('.video-row[data-asset-id="ASSET-C0001"]')
    expect(first).to_contain_text("2026. 10. 30. · C0001.MP4")
    expect(first).to_contain_text("source/CLIP/C0001.MP4")
    expect(first).to_contain_text("1:01")
    expect(first).to_contain_text("154 MB")
    expect(first).to_contain_text("mp4")
    expect(first).to_contain_text("h264 · 1920×1080 · 19.8 Mbps")
    expect(first).to_contain_text("aac · 48 kHz · 2ch")
    assert len(media_requests) == 1, f"unexpected media request count: {media_requests}"

    disclosure.locator(".child-recent").click()
    expect(disclosure).to_have_attribute("data-open", "false")
    expect(disclosure.locator(".video-row")).to_have_count(0)
    disclosure.locator(".child-recent").click()
    expect(disclosure.locator(".video-row")).to_have_count(2)
    assert len(media_requests) == 1, f"cached disclosure requested media again: {media_requests}"

    disclosure.locator('a[href="#/jobs/JOB-SOURCE"]').click()
    expect(page).to_have_url(base_url + "/#/jobs/JOB-SOURCE")
    job_media = page.locator("#job-media")
    expect(job_media).to_have_attribute("data-open", "false")
    expect(job_media.locator(".video-row")).to_have_count(0)

    def measured_job(route):
        response = route.fetch()
        payload = response.json()
        first = next(item for item in payload["data"] if item["original_asset_id"] == "ASSET-C0001")
        first["speech_assessment"] = {
            "decision": "TRANSCRIBE", "reason": "SPEECH_DETECTED", "method": "fixture@1", "model_sha256": "f" * 64,
            "stream_index": 1, "windows": 64, "analyzed_millis": 61200, "speech_millis": 1920, "music_millis": 40320,
            "crowd_millis": 960, "first_speech_millis": 58240, "speech_range_count": 1,
        }
        route.fulfill(response=response, json=payload)

    page.route("**/api/v1/jobs/JOB-SOURCE/media", measured_job)
    job_media.locator(".media-toggle").click()
    expect(job_media.locator(".video-row")).to_have_count(2)
    assert len(media_requests) == 2, f"Job detail did not load its own disclosure: {media_requests}"
    speech = job_media.locator('[data-asset-id="ASSET-C0001"] .speech-evidence')
    speech.locator("summary").click()
    for fact in ["전사 대상", "SPEECH_DETECTED", "fixture@1", "f" * 64, "64개", "61.2초", "발화 1.92초", "음악 40.32초", "군중 0.96초", "저장된 발화 구간 · 1개", "첫 발화 · 58.24초", "오디오 스트림 · 1"]:
        expect(speech).to_contain_text(fact)
    expect(job_media.locator('[data-asset-id="ASSET-C0002"] .speech-evidence')).to_have_count(0)
    expect(job_media.locator('[data-asset-id="ASSET-C0002"]')).to_contain_text("음성 판정 미기록")
    browser.close()
