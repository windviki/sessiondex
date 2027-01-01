"use strict";

const fs = require("node:fs");
const path = require("node:path");

const PLATFORM_PACKAGES = Object.freeze({
  "darwin-arm64": {
    pkg: "@aixyzstudio/sessiondex-darwin-arm64",
    bin: "bin/sessiondex",
  },
  "darwin-x64": {
    pkg: "@aixyzstudio/sessiondex-darwin-x64",
    bin: "bin/sessiondex",
  },
  "linux-arm64": {
    pkg: "@aixyzstudio/sessiondex-linux-arm64",
    bin: "bin/sessiondex",
  },
  "linux-x64": {
    pkg: "@aixyzstudio/sessiondex-linux-x64",
    bin: "bin/sessiondex",
  },
  "win32-arm64": {
    pkg: "@aixyzstudio/sessiondex-win32-arm64",
    bin: "bin/sessiondex.exe",
  },
  "win32-x64": {
    pkg: "@aixyzstudio/sessiondex-win32-x64",
    bin: "bin/sessiondex.exe",
  },
});

function platformKey(platform = process.platform, arch = process.arch) {
  return `${platform}-${arch}`;
}

function getPlatformTarget(platform = process.platform, arch = process.arch) {
  return PLATFORM_PACKAGES[platformKey(platform, arch)] || null;
}

function resolveBinaryPath(options = {}) {
  const env = options.env || process.env;
  const override = env.SESSIONDEX_BINARY_PATH;
  if (override && override.trim()) {
    const p = path.resolve(override.trim());
    if (!fs.existsSync(p)) {
      throw new Error(
        `SESSIONDEX_BINARY_PATH points to a missing file: ${p}`
      );
    }
    return p;
  }

  const platform = options.platform || process.platform;
  const arch = options.arch || process.arch;
  const target = getPlatformTarget(platform, arch);
  if (!target) {
    const supported = Object.keys(PLATFORM_PACKAGES).join(", ");
    throw new Error(
      `Unsupported platform ${platform}/${arch} for sessiondex. ` +
        `Supported targets: ${supported}. ` +
        `You can build from source with Go 1.24+ (https://github.com/windviki/sessiondex).`
    );
  }

  const resolver = options.resolve || require.resolve;
  try {
    return resolver(`${target.pkg}/${target.bin}`);
  } catch (err) {
    throw new Error(
      `Could not locate native sessiondex binary package "${target.pkg}" ` +
        `for ${platform}/${arch}.\n` +
        `Make sure optional dependencies were not skipped (avoid --omit=optional / --no-optional), ` +
        `or reinstall via:\n` +
        `  npm install -g @aixyzstudio/sessiondex\n` +
        `Alternatively download the prebuilt binary from https://github.com/windviki/sessiondex/releases ` +
        `or set SESSIONDEX_BINARY_PATH.\n` +
        `Underlying error: ${err && err.message ? err.message : String(err)}`
    );
  }
}

module.exports = {
  PLATFORM_PACKAGES,
  platformKey,
  getPlatformTarget,
  resolveBinaryPath,
};
