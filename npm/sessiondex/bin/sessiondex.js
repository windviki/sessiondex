#!/usr/bin/env node
"use strict";

const { spawn } = require("node:child_process");
const { resolveBinaryPath } = require("../lib/resolve");

let binPath;
try {
  binPath = resolveBinaryPath();
} catch (err) {
  process.stderr.write(`sessiondex: ${err.message}\n`);
  process.exit(1);
}

const child = spawn(binPath, process.argv.slice(2), {
  stdio: "inherit",
  windowsHide: false,
});

const forwardSignal = (sig) => {
  if (child.exitCode === null && !child.killed) {
    try {
      child.kill(sig);
    } catch {
      // Child already exited.
    }
  }
};

process.on("SIGINT", () => forwardSignal("SIGINT"));
process.on("SIGTERM", () => forwardSignal("SIGTERM"));
if (process.platform !== "win32") {
  process.on("SIGHUP", () => forwardSignal("SIGHUP"));
}

child.on("error", (err) => {
  process.stderr.write(`sessiondex: failed to start ${binPath}: ${err.message}\n`);
  process.exit(1);
});

child.on("exit", (code, signal) => {
  if (signal) {
    process.kill(process.pid, signal);
    return;
  }
  process.exit(code === null ? 1 : code);
});
