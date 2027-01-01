import assert from "node:assert/strict";
import { execFileSync } from "node:child_process";
import fs from "node:fs";
import path from "node:path";
import test from "node:test";
import { fileURLToPath } from "node:url";
import { createRequire } from "node:module";

const require = createRequire(import.meta.url);
const __dirname = path.dirname(fileURLToPath(import.meta.url));
const repoRoot = path.resolve(__dirname, "..", "..");
const resolveMod = require(path.join(repoRoot, "npm", "sessiondex", "lib", "resolve.js"));
const wrapperBin = path.join(repoRoot, "npm", "sessiondex", "bin", "sessiondex.js");

test("all 6 platform targets resolve cleanly", () => {
  const expected = [
    ["darwin", "arm64", "@aixyzstudio/sessiondex-darwin-arm64", "bin/sessiondex"],
    ["darwin", "x64", "@aixyzstudio/sessiondex-darwin-x64", "bin/sessiondex"],
    ["linux", "arm64", "@aixyzstudio/sessiondex-linux-arm64", "bin/sessiondex"],
    ["linux", "x64", "@aixyzstudio/sessiondex-linux-x64", "bin/sessiondex"],
    ["win32", "arm64", "@aixyzstudio/sessiondex-win32-arm64", "bin/sessiondex.exe"],
    ["win32", "x64", "@aixyzstudio/sessiondex-win32-x64", "bin/sessiondex.exe"],
  ];
  for (const [platform, arch, pkg, bin] of expected) {
    const got = resolveMod.getPlatformTarget(platform, arch);
    assert.deepEqual(got, { pkg, bin });
    const fakePath = `/fake/${pkg}/${bin}`;
    const resolved = resolveMod.resolveBinaryPath({
      env: {},
      platform,
      arch,
      resolve: (id) => {
        assert.equal(id, `${pkg}/${bin}`);
        return fakePath;
      },
    });
    assert.equal(resolved, fakePath);
  }
});

test("unsupported platform returns actionable error", () => {
  assert.throws(
    () => resolveMod.resolveBinaryPath({ env: {}, platform: "freebsd", arch: "x64" }),
    /Unsupported platform freebsd\/x64/
  );
});

test("missing optional dependency returns actionable error", () => {
  assert.throws(
    () =>
      resolveMod.resolveBinaryPath({
        env: {},
        platform: "linux",
        arch: "x64",
        resolve: () => {
          throw new Error("Cannot find module");
        },
      }),
    /--omit=optional/
  );
});

test("wrapper executes real binary via SESSIONDEX_BINARY_PATH", (t) => {
  const localBin = path.join(repoRoot, "bin", process.platform === "win32" ? "sessiondex.exe" : "sessiondex");
  if (!fs.existsSync(localBin)) {
    t.skip("bin/sessiondex not built yet");
    return;
  }
  const out = execFileSync(process.execPath, [wrapperBin, "version"], {
    env: { ...process.env, SESSIONDEX_BINARY_PATH: localBin },
    encoding: "utf8",
  });
  assert.match(out, /^sessiondex \S+/);
});
