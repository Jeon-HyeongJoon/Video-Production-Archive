import re
import sys

from playwright.sync_api import expect, sync_playwright


def check_progress_colors(meter, theme, progress):
    expect(meter.page.locator("html")).to_have_attribute("data-theme", theme)
    expect(meter).to_be_visible()
    expect(meter).to_have_attribute("aria-valuenow", str(round(100 * progress)))
    colors, widths = meter.evaluate("""bar => {
        const parts = [bar.firstElementChild, bar];
        return [parts.map(part => getComputedStyle(part).backgroundColor),
                parts.map(part => part.getBoundingClientRect().width)];
    }""")
    assert 0 < widths[0] < widths[1] and abs(widths[0] - widths[1] * progress) < 1, widths
    opaque = [re.fullmatch(r"rgb\((\d+), (\d+), (\d+)\)", color) for color in colors]
    assert all(opaque), colors
    fill, track = [tuple(map(int, match.groups())) for match in opaque]
    assert fill[1] > max(fill[0], fill[2]) and track[0] == track[1] == track[2], colors

    def luminance(rgb):
        channels = [value / 255 for value in rgb]
        linear = [v / 12.92 if v <= 0.04045 else ((v + 0.055) / 1.055) ** 2.4 for v in channels]
        return sum(v * weight for v, weight in zip(linear, (0.2126, 0.7152, 0.0722)))

    low, high = sorted((luminance(fill), luminance(track)))
    contrast = (high + 0.05) / (low + 0.05)
    assert contrast >= 3, (theme, colors, contrast)
    print(f"{theme}: {progress:.0%} progress, {colors[0]} on {colors[1]}, contrast {contrast:.2f}:1")


with sync_playwright() as playwright:
    browser = playwright.chromium.launch()
    page = browser.new_page(viewport={"width": 1440, "height": 900}, color_scheme="light", locale="ko-KR")
    def counts(route):
        response = route.fetch()
        payload = response.json()
        run = next(w for w in payload["data"] if w["work_id"] == "ARCHIVE-RUN-1")
        run.update(completed_jobs=1, effective_jobs=2, items={
            "operation": "RENDER_RECORDING", "total": 5, "completed": 0, "current": 1, "name": "긴 녹화.mp4",
            "position_millis": 62000, "duration_millis": 1755000, "attempt": 2,
        })
        route.fulfill(response=response, json=payload)

    page.route("**/api/v1/work", counts)
    page.goto(sys.argv[1], wait_until="networkidle")

    links = page.locator("#menu .menu-link")
    expect(links).to_have_count(3)
    expect(links.locator(".menu-label")).to_have_text(["작업 생성", "작업 관리", "장비·에이전트"])
    expect(links.first).to_have_attribute("data-menu", "create")
    expect(links.nth(1)).to_have_attribute("data-menu", "jobs")
    expect(links.nth(1)).to_have_attribute("aria-current", "page")
    expect(page.locator("#new-job, #new-job-form")).to_have_count(0)

    # One multi-folder ArchiveRun is a single user-facing work item. Its
    # internal folder Jobs are not flattened beside the standalone Job.
    expect(page.locator("#active-jobs .section-title")).to_have_text("진행 중 2")
    archive_run = page.locator('#active-jobs .work-row[data-work-id="ARCHIVE-RUN-1"]')
    expect(archive_run).to_be_visible()
    expect(archive_run.locator(".item-progress")).to_contain_text("하위 작업 1/2개 완료 · 영상 0/5개 완료 · 1번째 긴 녹화.mp4 · 1:02 / 29:15 · 2번째 시도")
    # The row names the drive, its first folder and the rest as a count; the
    # work ID stays faint beside them.
    expect(archive_run.locator(".job-name b")).to_have_text("VOLUME-1")
    expect(archive_run.locator(".work-scope")).to_contain_text("broken 외 7개 · 영상 795")
    expect(archive_run.locator(".faint-id")).to_have_text("ARCHIVE-RUN-1")
    # A row opens into its folders; the work screen is one link further.
    archive_run.click()
    expect(archive_run).to_have_attribute("aria-expanded", "true")
    block = page.locator('#active-jobs .work-block[data-work-id="ARCHIVE-RUN-1"]')
    expect(block.locator(".child-row")).to_have_count(8)
    expect(block.locator(".children-head a")).to_have_attribute("href", "#/runs/ARCHIVE-RUN-1")
    archive_run.click()
    expect(archive_run).to_have_attribute("aria-expanded", "false")
    expect(page.locator('#active-jobs .work-row[data-work-id="JOB-RUNNING"]')).to_be_visible()
    expect(page.locator('#active-jobs .work-row[data-work-id="JOB-REVIEW"]')).to_have_count(0)

    # Queue admission is visible as its own operational list instead of being
    # mixed into running work. It is still a projection of persisted Job/Step.
    queue = page.locator("#queued-jobs")
    expect(queue.locator(".section-title")).to_have_text("시작 대기 1")
    queued = queue.locator('.work-row[data-work-id="JOB-QUEUED"]')
    expect(queued).to_be_visible()
    expect(queued.locator(".job-state")).to_have_text("시작 대기")
    expect(page.locator('#active-jobs .work-row[data-work-id="JOB-QUEUED"]')).to_have_count(0)

    # Job failures and human waits are the collapsible attention list. Folder,
    # Worker and Host problems stay in alerts and their owning detail screens.
    attention = page.locator("#attention-jobs")
    toggle = attention.locator(".lane-toggle")
    expect(attention).to_have_attribute("data-open", "true")
    expect(toggle).to_have_text("직접 확인할 항목 1")
    expect(attention.locator('.work-row[data-work-id="JOB-REVIEW"]')).to_be_visible()
    expect(attention.locator('.work-row[data-work-id="JOB-REVIEW"] .job-state')).to_have_text("직접 확인 필요")
    expect(attention.locator(".work-row")).to_have_count(1)
    toggle.click()
    expect(attention).to_have_attribute("data-open", "false")
    expect(attention.locator(".work-row")).to_have_count(0)
    toggle.click()
    expect(attention.locator('.work-row[data-work-id="JOB-REVIEW"]')).to_be_visible()

    # Progress shows only on running rows; the Worker waits on each row's hover.
    expect(page.locator("#active-jobs .work-row .meter")).to_have_count(2)
    expect(page.locator("#queued-jobs .meter, #attention-jobs .meter, #completed-jobs .meter")).to_have_count(0)
    expect(archive_run).to_have_attribute("title", re.compile("Worker WORKER-1"))

    # Finished work starts folded; its count stays on the summary.
    expect(page.locator("#completed-jobs")).to_have_attribute("data-open", "false")
    # Search and the bell sit on top of the sidebar and settings at its foot;
    # there is no top bar, and the theme choice lives inside settings.
    expect(page.locator(".sidebar .side-tools #search-text")).to_be_visible()
    expect(page.locator(".sidebar .side-tools #alert-button")).to_be_visible()
    expect(page.locator(".sidebar .side-foot #open-settings")).to_be_visible()
    expect(page.locator(".topbar, #theme-switch")).to_have_count(0)
    work = page.request.get(sys.argv[1] + "/api/v1/work").json()["data"]
    progress = next(item["progress"] for item in work if item["work_id"] == "ARCHIVE-RUN-1")
    meter = archive_run.get_by_role("progressbar")
    check_progress_colors(meter, "dark", progress)
    page.locator("#open-settings").click()
    page.locator('[data-theme-choice="light"]').click()
    page.locator('#menu [data-menu="jobs"]').click()
    check_progress_colors(meter, "light", progress)

    def idle_work(route):
        payload = route.fetch().json()
        payload["data"] = [row for row in payload["data"] if row["state"] not in ("ACTIVE", "QUEUED")]
        route.fulfill(json=payload)

    page.route("**/api/v1/work", idle_work)
    page.reload(wait_until="networkidle")
    expect(page.locator(".lane").first).to_have_id("attention-jobs")
    expect(page.locator(".idle-summary")).to_have_text("진행 중 0 · 시작 대기 0")
    expect(page.locator("#active-jobs, #queued-jobs")).to_have_count(0)
    attention_row = page.locator("#attention-jobs .work-row").first
    expect(attention_row.locator(".faint-id")).to_have_count(0)
    attention_row.click()
    expect(attention_row.locator(".faint-id")).to_be_visible()
    def named_work(route):
        payload = route.fetch().json()
        next(row for row in payload["data"] if row["work_id"] == "ARCHIVE-RUN-1")["title"] = "남양주 주일정오예배"
        route.fulfill(json=payload)

    page.unroute("**/api/v1/work", idle_work)
    page.route("**/api/v1/work", named_work)
    page.reload(wait_until="networkidle")
    expect(archive_run.locator(".job-name b")).to_have_text("남양주 주일정오예배")
    expect(archive_run.locator(".work-scope")).to_contain_text("VOLUME-1 · 영상 795")
    browser.close()
