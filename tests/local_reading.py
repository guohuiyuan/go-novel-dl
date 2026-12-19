"""Offline compatibility and latency test. Pass one or more novel-dl executables."""

import io
import json
import os
from pathlib import Path
import socket
import sqlite3
import statistics
import subprocess
import sys
import tempfile
import time
from urllib.parse import quote
from urllib.request import Request, urlopen
from xml.etree import ElementTree
from zipfile import ZipFile


def seed(root, book_id, count):
    folder = root / "data" / "raw_data" / "esjzone" / book_id
    folder.mkdir(parents=True)
    info = dict(id=book_id, site="esjzone", title="测试", author="writer", chapter_count=count)
    (folder / "book_info.raw.json").write_text(json.dumps(info), encoding="utf8")
    (folder / "pipeline.json").write_text('{"latest_stage":"raw","stages":["raw"]}', encoding="utf8")
    db = sqlite3.connect(folder / "chapters.raw.sqlite")
    # Legacy library schema with only the original composite index.
    db.executescript("""
        CREATE TABLE chapters (id INTEGER PRIMARY KEY, chapter_id TEXT, title TEXT,
            content TEXT, url TEXT, volume TEXT, order_index INTEGER, downloaded NUMERIC,
            created_at DATETIME, updated_at DATETIME);
        CREATE UNIQUE INDEX idx_chapter_unique ON chapters(chapter_id,order_index);
    """)
    body = "这是正文。" * 600
    db.executemany("INSERT INTO chapters VALUES (?, ?, ?, ?, ?, '', ?, 1, NULL, NULL)",
                   ((n, str(n), f"第{n}章", body + str(n), f"/{n}", n) for n in range(1, count + 1)))
    db.commit()
    db.close()


def check(exe, root):
    env = dict(os.environ, NOVEL_DL_DESKTOP_EXE=str(exe), NOVEL_DL_SITE_DB=str(root / "data/site_catalog.db"))
    subprocess.run([exe, "export", "--site", "esjzone", "--format", "txt,html,epub", "2"],
                   cwd=root, env=env, check=True, capture_output=True, timeout=30)
    with socket.socket() as sock:
        sock.bind(("127.0.0.1", 0))
        port = sock.getsockname()[1]

    def request(path, body=None):
        data = None if body is None else json.dumps(body).encode()
        req = Request(f"http://127.0.0.1:{port}/novel/" + path, data, {"Content-Type": "application/json"})
        with urlopen(req, timeout=60) as response:
            return response.read()

    with (root / "server.log").open("wb") as log:
        server = subprocess.Popen([exe, "web", "--port", str(port), "--no-browser"], cwd=root,
                                  env=env, stdout=log, stderr=subprocess.STDOUT)
        try:
            for _ in range(100):
                try:
                    if json.loads(request("healthz"))["status"] == "ok":
                        break
                except OSError:
                    time.sleep(.1)
            else:
                raise RuntimeError("server failed to start")
            assert b"<html" in request("/")
            query = "site=esjzone&book_id=1&local=true"
            assert json.loads(request("api/books/cached?" + query))["cached"]
            for path in ["chapter-content", "books/detail"]:
                samples = []
                for n in [1101, 2103, 999, 3000, 2017]:
                    suffix = f"&chapter_id={n}" if path == "chapter-content" else f"&chapter_page={n}&chapter_page_size=1"
                    start = time.perf_counter()
                    response = json.loads(request("api/" + path + "?" + query + suffix))
                    samples.append((time.perf_counter() - start) * 1000)
                    if path == "books/detail":
                        assert response["chapter_page"]["total"] == 3000
                        chapter, = response["book"]["chapters"]
                    else:
                        chapter = response["chapter"]
                    assert chapter["id"] == str(n) and chapter["content"] == "这是正文。" * 600 + str(n)
                print(exe.name, path, f"median {statistics.median(samples):.3f} ms", flush=True)

            task = json.loads(request("api/download-tasks", dict(site="esjzone", book_id="2",
                              target="export", formats=["txt", "html", "epub"])))["task"]
            for _ in range(100):
                task = json.loads(request("api/download-tasks/" + task["id"]))["task"]
                if task["status"] in ("completed", "failed"):
                    break
                time.sleep(.1)
            assert task["status"] == "completed" and len(task["exported"]) == 3, task
            for name in task["exported"]:
                data = request("api/download-file?path=" + quote(name))
                assert data == (root / name).read_bytes()
                if name.endswith(".epub"):
                    with ZipFile(io.BytesIO(data)) as archive:
                        assert archive.namelist()[0] == "mimetype" and archive.testzip() is None
                        assert archive.read("mimetype") == b"application/epub+zip"
                        for entry in archive.namelist():
                            if entry.endswith((".xml", ".xhtml", ".opf")):
                                ElementTree.fromstring(archive.read(entry))
                        data = archive.read("OEBPS/chap_2.xhtml")
                assert "这是正文。2" in data.decode("utf8")
        finally:
            server.terminate()
            server.wait(timeout=10)
    logs = (root / "server.log").read_text(encoding="utf8", errors="replace")
    assert not any(word in logs.lower() for word in ("panic", "fatal", "error", "warn:", "| 500")), logs
    print(exe.name, "CLI, Web, local exports and log checks passed")


if __name__ == "__main__":
    if len(sys.argv) < 2:
        raise SystemExit("usage: python tests/local_reading.py EXE [EXE ...]")
    for arg in sys.argv[1:]:
        with tempfile.TemporaryDirectory() as temp:
            seed(Path(temp), "1", 3000)
            seed(Path(temp), "2", 2)
            check(Path(arg).resolve(), Path(temp))
