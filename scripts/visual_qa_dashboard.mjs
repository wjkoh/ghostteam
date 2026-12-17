#!/usr/bin/env node
// Zero-dependency Chrome DevTools Protocol (CDP) Visual QA harness for the GhostTeam Approval Inbox.
// Audits desktop (1440x900) and mobile (390x844) layouts for overflow, clipped controls, preview bubble rendering,
// blockquote styling, and console errors, and optionally captures full-page screenshots.

import { spawn } from "node:child_process";
import fs from "node:fs";
import path from "node:path";

const args = process.argv.slice(2);
const arg = (name, fallback = "") => {
  const idx = args.indexOf(name);
  return idx >= 0 && idx + 1 < args.length ? args[idx + 1] : fallback;
};

const baseURL = arg("--url");
const token = arg("--token");
const chromeBin = arg("--chrome");
const outDir = arg("--out-dir", "");

if (!baseURL || !token || !chromeBin) {
  console.error("Usage: visual_qa_dashboard.mjs --url <http://...> --token <tok> --chrome <bin> [--out-dir <dir>]");
  process.exit(2);
}

const debugPort = 19222 + Math.floor(Math.random() * 10000);
const userDataDir = fs.mkdtempSync("/tmp/ghostteam-visual-qa-");

const chrome = spawn(
  chromeBin,
  [
    "--headless=new",
    "--disable-gpu",
    "--no-sandbox",
    "--disable-dev-shm-usage",
    `--remote-debugging-port=${debugPort}`,
    `--user-data-dir=${userDataDir}`,
    "about:blank",
  ],
  { stdio: ["ignore", "pipe", "pipe"] }
);

async function waitForCDP(timeoutMs = 15000) {
  const deadline = Date.now() + timeoutMs;
  while (Date.now() < deadline) {
    try {
      const res = await fetch(`http://127.0.0.1:${debugPort}/json/list`);
      if (res.ok) {
        const list = await res.json();
        const page = list.find((t) => t.type === "page" && t.webSocketDebuggerUrl);
        if (page) return page.webSocketDebuggerUrl;
      }
    } catch {}
    await new Promise((r) => setTimeout(r, 150));
  }
  throw new Error("Timed out waiting for Chrome DevTools Protocol");
}

class CDPClient {
  constructor(ws) {
    this.ws = ws;
    this.nextId = 1;
    this.pending = new Map();
    this.consoleErrors = [];
    ws.addEventListener("message", (ev) => {
      const msg = JSON.parse(ev.data.toString());
      if (msg.id && this.pending.has(msg.id)) {
        const { resolve, reject } = this.pending.get(msg.id);
        this.pending.delete(msg.id);
        if (msg.error) reject(new Error(msg.error.message || JSON.stringify(msg.error)));
        else resolve(msg.result);
      } else if (msg.method === "Runtime.exceptionThrown") {
        this.consoleErrors.push(JSON.stringify(msg.params));
      }
    });
  }
  send(method, params = {}) {
    const id = this.nextId++;
    return new Promise((resolve, reject) => {
      this.pending.set(id, { resolve, reject });
      this.ws.send(JSON.stringify({ id, method, params }));
    });
  }
  async eval(expression) {
    const res = await this.send("Runtime.evaluate", { expression, returnByValue: true, awaitPromise: true });
    if (res.exceptionDetails) {
      throw new Error(`JS exception: ${JSON.stringify(res.exceptionDetails)}`);
    }
    return res.result?.value;
  }
}

async function waitForLoad(cdp, targetURL) {
  await cdp.send("Page.navigate", { url: targetURL });
  for (let i = 0; i < 60; i++) {
    const state = await cdp.eval("document.readyState");
    if (state === "complete") break;
    await new Promise((r) => setTimeout(r, 100));
  }
  await new Promise((r) => setTimeout(r, 200));
}

async function auditViewport(cdp, label, width, height, targetURL) {
  await cdp.send("Emulation.setDeviceMetricsOverride", {
    width,
    height,
    deviceScaleFactor: 2,
    mobile: width < 600,
  });
  await waitForLoad(cdp, targetURL);

  const report = await cdp.eval(`(() => {
    const doc = document.documentElement;
    const vw = window.innerWidth;
    const sw = doc.scrollWidth;
    const clipped = [];
    for (const el of document.querySelectorAll("button, select, input, textarea, .card, .tg-preview, .tg-preview blockquote")) {
      const r = el.getBoundingClientRect();
      if (r.width === 0 || r.height === 0) continue;
      if (r.right > vw + 2 || r.left < -2) {
        clipped.push({ tag: el.tagName, cls: el.className, left: Math.round(r.left), right: Math.round(r.right), vw });
      }
    }
    return {
      title: document.title,
      vw,
      scrollWidth: sw,
      overflowPx: Math.max(0, sw - vw),
      cardCount: document.querySelectorAll(".card").length,
      previewCount: document.querySelectorAll(".tg-preview").length,
      blockquoteCount: document.querySelectorAll(".tg-preview blockquote").length,
      linkCount: document.querySelectorAll(".tg-preview a").length,
      selectCount: document.querySelectorAll("select").length,
      clipped,
    };
  })()`);

  if (outDir) {
    fs.mkdirSync(outDir, { recursive: true });
    const shot = await cdp.send("Page.captureScreenshot", { format: "png", captureBeyondViewport: true });
    fs.writeFileSync(path.join(outDir, `${label}.png`), Buffer.from(shot.data, "base64"));
  }

  return report;
}

try {
  const wsURL = await waitForCDP();
  const ws = new WebSocket(wsURL);
  await new Promise((resolve, reject) => {
    ws.addEventListener("open", resolve, { once: true });
    ws.addEventListener("error", reject, { once: true });
  });
  const cdp = new CDPClient(ws);
  await cdp.send("Page.enable");
  await cdp.send("Runtime.enable");

  const results = {};
  // 1. Audit unauthenticated login gate.
  results.login_mobile = await auditViewport(cdp, "login-mobile", 390, 844, `${baseURL}/`);
  if (results.login_mobile.overflowPx > 0) {
    throw new Error(`Login mobile horizontal overflow: ${JSON.stringify(results.login_mobile)}`);
  }

  // 2. Authenticate via magic-link token and audit desktop + mobile inbox.
  results.inbox_desktop = await auditViewport(cdp, "inbox-desktop", 1440, 900, `${baseURL}/?token=${encodeURIComponent(token)}`);
  results.inbox_mobile = await auditViewport(cdp, "inbox-mobile", 390, 844, `${baseURL}/`);

  for (const key of ["inbox_desktop", "inbox_mobile"]) {
    const r = results[key];
    if (r.overflowPx > 0) {
      throw new Error(`${key} horizontal overflow (${r.overflowPx}px): ${JSON.stringify(r)}`);
    }
    if (r.clipped.length > 0) {
      throw new Error(`${key} clipped elements: ${JSON.stringify(r.clipped)}`);
    }
    if (r.previewCount < 2 || r.blockquoteCount < 1 || r.linkCount < 2) {
      throw new Error(`${key} missing expected rendered Telegram preview elements: ${JSON.stringify(r)}`);
    }
  }
  if (cdp.consoleErrors.length > 0) {
    throw new Error(`Browser runtime exceptions: ${cdp.consoleErrors.join("; ")}`);
  }

  console.log(JSON.stringify({ ok: true, results }));
  ws.close();
} finally {
  chrome.kill("SIGKILL");
  await new Promise((r) => chrome.once("exit", r));
  try {
    fs.rmSync(userDataDir, { recursive: true, force: true, maxRetries: 5, retryDelay: 50 });
  } catch {}
}
