#!/usr/bin/env python3
"""Run with python tests/test-admin-first-login.py (requires Playwright and Chromium)."""

import os
from pathlib import Path
import socket
import subprocess
import tempfile
import time
from urllib.error import URLError
from urllib.request import urlopen

from playwright.sync_api import expect, sync_playwright


ROOT = Path(__file__).resolve().parents[1]


def check_login_flow(page, base):
    dashboard_requests = []
    page.on("request", lambda request: dashboard_requests.append(request.url)
            if request.url == base + "/api/stats" else None)
    page.goto(base)
    page.get_by_placeholder("Password", exact=True).fill("admin123")
    page.get_by_role("button", name="Sign in").click()

    change_title = page.get_by_role("heading", name="Change your password to continue")
    dashboard = page.get_by_role("heading", name="Dashboard", exact=True)
    expect(change_title).to_be_visible()
    expect(dashboard).to_have_count(0)
    assert page.request.get(base + "/api/stats").status == 403

    page.evaluate("sessionStorage.setItem('m365_admin_session', '1')")
    page.reload()
    expect(change_title).to_be_visible()
    expect(dashboard).to_have_count(0)
    assert not dashboard_requests, dashboard_requests

    page.get_by_label("Current password", exact=True).fill("admin123")
    new_password = page.get_by_label("New password", exact=True)
    confirm = page.get_by_label("Confirm new password", exact=True)
    change = page.get_by_role("button", name="Change password", exact=True)
    new_password.fill("weak")
    confirm.fill("different")
    change.click()
    expect(page.get_by_role("alert")).to_have_text("The new passwords do not match")
    confirm.fill("weak")
    change.click()
    expect(page.get_by_role("alert")).to_have_text("new password must be at least 12 characters")
    expect(change_title).to_be_visible()

    replacement = "N3ptune!C0smic$Tr41l"
    new_password.fill(replacement)
    confirm.fill(replacement)
    change.click()
    expect(page.get_by_role("heading", name="Administrator Login")).to_be_visible()
    assert page.request.get(base + "/api/admin/session").json()["authenticated"] is False
    assert not dashboard_requests, dashboard_requests

    page.get_by_placeholder("Password", exact=True).fill(replacement)
    page.get_by_role("button", name="Sign in").click()
    expect(dashboard).to_be_visible()
    expect(change_title).to_have_count(0)
    page.reload()
    expect(dashboard).to_be_visible()
    expect(change_title).to_have_count(0)


def main():
    with tempfile.TemporaryDirectory() as work:
        work = Path(work)
        server = work / ("server.exe" if os.name == "nt" else "server")
        subprocess.run(["go", "build", "-o", str(server), "./cmd/server"], cwd=ROOT, check=True)
        with socket.socket() as sock:
            sock.bind(("127.0.0.1", 0))
            port = sock.getsockname()[1]
        base = f"http://127.0.0.1:{port}"
        env = {key: value for key, value in os.environ.items() if not key.startswith("M365_")}
        env.update(M365_LISTEN=f"127.0.0.1:{port}", M365_DATA_DIR=str(work / "data"))
        with subprocess.Popen([str(server)], cwd=work, env=env) as process:
            try:
                deadline = time.monotonic() + 10
                while True:
                    try:
                        with urlopen(base + "/api/admin/session", timeout=1):
                            break
                    except URLError:
                        if process.poll() is not None or time.monotonic() >= deadline:
                            raise
                        time.sleep(0.1)
                with sync_playwright() as playwright:
                    browser = playwright.chromium.launch()
                    try:
                        check_login_flow(browser.new_page(locale="en-US"), base)
                    finally:
                        browser.close()
            finally:
                process.terminate()
    print("Admin first-login browser regression passed")


if __name__ == "__main__":
    main()
