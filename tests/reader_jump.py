"""Run python -B tests/reader_jump.py EXE with Python Playwright and Edge or Chromium installed."""

import os
from pathlib import Path
import socket
import sqlite3
import subprocess
import sys
import tempfile
import time
from urllib.request import urlopen

from playwright.sync_api import sync_playwright

from local_reading import seed


def check_reader(page, base):
    errors, details, requests = [], [], []
    page.on("pageerror", lambda err: errors.append(err))
    page.on("response", lambda r: details.append(r) if "/api/books/detail?" in r.url else None)
    page.on("request", lambda r: requests.append(r.url) if "/api/chapter-content?" in r.url else None)
    page.route("**/*", lambda route: route.continue_() if route.request.url.startswith(base) else route.abort())
    page.goto(base + "?view=reader&site=esjzone&book_id=1&chapter_id=1&local=1")
    page.wait_for_selector(".reader-chapter-block")
    assert page.locator("#readerProgress").text_content() == "1 / 5400"
    assert details and all("catalog_only=1" in r.url for r in details)
    size = sum(len(r.body()) for r in details)
    assert size < 1_000_000, size

    def verify(n):
        page.wait_for_function("!readerState.transitioning")
        assert page.locator("#readerTitle").text_content() == f"第{n}章"
        assert page.locator(".reader-chapter-block").text_content().endswith("。" + str(n))
        assert page.evaluate("currentReaderSnapshot().chapter_id") == str(n)

    def catalog(n):
        page.evaluate("showReaderCatalog()")
        assert page.locator('#readerCatalogList [aria-current="true"]').text_content() == f"{n}. 第{n}章"

    items = page.locator(".reader-catalog-item")
    order = page.locator("#readerCatalogOrderButton")
    catalog(1)
    assert items.first.text_content() == "1. 第1章"
    order.click()
    assert items.first.text_content() == "5400. 第5400章"
    items.first.click()
    verify(5400)
    catalog(5400)
    items.nth(5400 - 2701).click()
    verify(2701)
    page.evaluate("transitionReaderChapter(1)")
    verify(2702)
    catalog(2702)
    order.click()
    items.first.click()
    verify(1)

    page.evaluate("setReaderPagePosition(1)")
    before = page.evaluate("currentReaderSnapshot()")
    assert before["page_index"] == 1
    catalog(1)
    items.nth(1999).click()
    page.get_by_text("本地没有该章正文", exact=False).wait_for()
    verify(1)
    assert page.evaluate("currentReaderSnapshot()") == before

    # Hold the first attempt past the progress timers, then simulate two timeouts.
    def timeout(route):
        page.wait_for_timeout(1700)
        assert page.evaluate("currentReaderSnapshot()") == before
        assert page.evaluate("readReaderSession().chapter_id") == "1"
        route.fulfill(status=504, json={"error": "timeout"})

    page.route("**/api/chapter-content?*chapter_id=4000&*", timeout)
    catalog(1)
    items.nth(3999).click()
    page.get_by_text("章节请求超时", exact=False).wait_for()
    verify(1)
    assert sum("chapter_id=4000&" in url for url in requests) == 2
    assert page.evaluate("currentReaderSnapshot()") == before
    assert all("local=1" in url for url in requests)
    assert not errors, errors
    print(f"5400 chapters, {size} catalog bytes; order, jumps, missing content, timeout and progress passed")


def run(exe, root):
    seed(root, "1", 5400)
    db = sqlite3.connect(root / "data/raw_data/esjzone/1/chapters.raw.sqlite")
    with db:
        db.execute("UPDATE chapters SET content='', downloaded=0 WHERE id=2000")
    db.close()
    env = dict(os.environ, NOVEL_DL_DESKTOP_EXE=str(exe), NOVEL_DL_SITE_DB=str(root / "data/site_catalog.db"))
    with socket.socket() as sock:
        sock.bind(("127.0.0.1", 0))
        port = sock.getsockname()[1]
    base = f"http://127.0.0.1:{port}/novel/"
    log = root / "server.log"
    with log.open("wb") as out, sync_playwright() as pw:
        server = subprocess.Popen([exe, "web", "--port", str(port), "--no-browser"], cwd=root,
                                  env=env, stdout=out, stderr=subprocess.STDOUT)
        try:
            browser = pw.chromium.launch(channel="msedge" if sys.platform == "win32" else "chromium")
            for _ in range(100):
                try:
                    urlopen(base + "healthz", timeout=1).close()
                    break
                except OSError:
                    time.sleep(.1)
            check_reader(browser.new_page(reduced_motion="reduce"), base)
            browser.close()
        finally:
            server.terminate()
            server.wait(timeout=10)
    logs = log.read_text(encoding="utf8", errors="replace").lower()
    assert not any(word in logs for word in ("panic", "fatal", "| 500", "error")), logs[-1000:]


if __name__ == "__main__":
    with tempfile.TemporaryDirectory() as temp:
        run(Path(sys.argv[1]).resolve(), Path(temp))
