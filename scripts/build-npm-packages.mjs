#!/usr/bin/env node
/**
 * Build (and optionally publish) the `@aixyzstudio/sessiondex` npm meta-package and all 6
 * native platform binary packages (`@aixyzstudio/sessiondex-<platform>-<arch>`)
 * from GitHub Release archives (`dist/release/sessiondex_<ver>_<goos>_<goarch>.*`).
 *
 * Usage:
 *   node scripts/build-npm-packages.mjs \
 *     --version 1.0.0 \
 *     --release-dir dist/release \
 *     --out-dir dist/npm \
 *     [--registry https://registry.npmjs.org/] \
 *     [--publish] \
 *     [--dry-run]
 */
import { execFileSync } from "node:child_process";
import fs from "node:fs";
import path from "node:path";
import { fileURLToPath } from "node:url";

const __dirname = path.dirname(fileURLToPath(import.meta.url));
const repoRoot = path.resolve(__dirname, "..");

const TARGETS = [
  { goos: "darwin", goarch: "arm64", os: "darwin", cpu: "arm64", archiveExt: "tar.gz", binName: "sessiondex" },
  { goos: "darwin", goarch: "amd64", os: "darwin", cpu: "x64", archiveExt: "tar.gz", binName: "sessiondex" },
  { goos: "linux", goarch: "arm64", os: "linux", cpu: "arm64", archiveExt: "tar.gz", binName: "sessiondex" },
  { goos: "linux", goarch: "amd64", os: "linux", cpu: "x64", archiveExt: "tar.gz", binName: "sessiondex" },
  { goos: "windows", goarch: "arm64", os: "win32", cpu: "arm64", archiveExt: "zip", binName: "sessiondex.exe" },
  { goos: "windows", goarch: "amd64", os: "win32", cpu: "x64", archiveExt: "zip", binName: "sessiondex.exe" },
];

function parseArgs(argv) {
  const opts = {
    version: "",
    releaseDir: path.join(repoRoot, "dist", "release"),
    outDir: path.join(repoRoot, "dist", "npm"),
    registry: "https://registry.npmjs.org/",
    publish: false,
    dryRun: false,
    tag: "",
  };
  for (let i = 0; i < argv.length; i++) {
    const a = argv[i];
    if (a === "--version") opts.version = (argv[++i] || "").replace(/^v/, "");
    else if (a === "--release-dir") opts.releaseDir = path.resolve(argv[++i] || "");
    else if (a === "--out-dir") opts.outDir = path.resolve(argv[++i] || "");
    else if (a === "--registry") opts.registry = argv[++i] || opts.registry;
    else if (a === "--tag") opts.tag = argv[++i] || "";
    else if (a === "--publish") opts.publish = true;
    else if (a === "--dry-run") opts.dryRun = true;
    else throw new Error(`Unknown argument: ${a}`);
  }
  if (!opts.version) {
    throw new Error("--version is required (e.g. --version 1.0.0)");
  }
  if (!opts.tag && opts.version.includes("-")) {
    opts.tag = "next";
  }
  return opts;
}

function extractBinary(archivePath, archiveExt, binName, destBinPath) {
  fs.mkdirSync(path.dirname(destBinPath), { recursive: true });
  const stageDir = fs.mkdtempSync(path.join(path.dirname(destBinPath), ".extract-"));
  try {
    if (archiveExt === "tar.gz") {
      execFileSync("tar", ["-xzf", archivePath, "-C", stageDir, binName], { stdio: "inherit" });
    } else if (archiveExt === "zip") {
      // Portable extraction via python3 zipfile (always present on Linux/macOS CI & container)
      execFileSync(
        "python3",
        [
          "-c",
          "import sys, zipfile; zf = zipfile.ZipFile(sys.argv[1]); zf.extract(sys.argv[2], sys.argv[3])",
          archivePath,
          binName,
          stageDir,
        ],
        { stdio: "inherit" }
      );
    } else {
      throw new Error(`Unsupported archive extension: ${archiveExt}`);
    }
    const extracted = path.join(stageDir, binName);
    if (!fs.existsSync(extracted)) {
      throw new Error(`Expected binary ${binName} not found inside ${archivePath}`);
    }
    fs.copyFileSync(extracted, destBinPath);
    if (!binName.endsWith(".exe")) {
      fs.chmodSync(destBinPath, 0o755);
    }
  } finally {
    fs.rmSync(stageDir, { recursive: true, force: true });
  }
}

function isPublished(pkgName, version, registry) {
  try {
    const out = execFileSync(
      "npm",
      ["view", `${pkgName}@${version}`, "version", "--registry", registry],
      { encoding: "utf8", stdio: ["ignore", "pipe", "pipe"] }
    ).trim();
    return out === version;
  } catch {
    return false;
  }
}

function publishDir(pkgDir, pkgName, version, opts) {
  if (!opts.dryRun && isPublished(pkgName, version, opts.registry)) {
    console.log(`[skip] ${pkgName}@${version} is already published on ${opts.registry}`);
    return;
  }
  const args = ["publish", "--registry", opts.registry, "--access", "public"];
  if (opts.tag) args.push("--tag", opts.tag);
  if (opts.dryRun) args.push("--dry-run");
  console.log(`[publish] ${pkgName}@${version} from ${pkgDir}`);
  execFileSync("npm", args, { cwd: pkgDir, stdio: "inherit" });
}

function main() {
  const opts = parseArgs(process.argv.slice(2));
  fs.rmSync(opts.outDir, { recursive: true, force: true });
  fs.mkdirSync(opts.outDir, { recursive: true });

  const readmePath = path.join(repoRoot, "README.md");
  const licensePath = path.join(repoRoot, "LICENSE");
  const optionalDeps = {};
  const builtPlatforms = [];

  for (const t of TARGETS) {
    const pkgName = `@aixyzstudio/sessiondex-${t.os}-${t.cpu}`;
    const archiveName = `sessiondex_${opts.version}_${t.goos}_${t.goarch}.${t.archiveExt}`;
    const archivePath = path.join(opts.releaseDir, archiveName);
    if (!fs.existsSync(archivePath)) {
      throw new Error(`Missing release archive: ${archivePath}`);
    }

    const pkgDir = path.join(opts.outDir, "platforms", `sessiondex-${t.os}-${t.cpu}`);
    const destBin = path.join(pkgDir, "bin", t.binName);
    extractBinary(archivePath, t.archiveExt, t.binName, destBin);

    const pkgJson = {
      name: pkgName,
      version: opts.version,
      description: `Prebuilt native sessiondex binary for ${t.os}/${t.cpu} (SQLite 3.55 + FTS5)`,
      license: "MIT",
      author: "windviki",
      homepage: "https://github.com/windviki/sessiondex#readme",
      repository: {
        type: "git",
        url: "git+https://github.com/windviki/sessiondex.git",
      },
      os: [t.os],
      cpu: [t.cpu],
      files: ["bin/", "LICENSE", "README.md"],
      preferUnplugged: true,
      publishConfig: {
        registry: opts.registry,
        access: "public",
      },
    };
    fs.writeFileSync(path.join(pkgDir, "package.json"), JSON.stringify(pkgJson, null, 2) + "\n");
    fs.copyFileSync(licensePath, path.join(pkgDir, "LICENSE"));
    fs.writeFileSync(
      path.join(pkgDir, "README.md"),
      `# ${pkgName}\n\nPrebuilt native \`sessiondex\` binary for \`${t.os}/${t.cpu}\`.\n\nInstall the main package instead:\n\n\`\`\`bash\nnpm install -g @aixyzstudio/sessiondex\n\`\`\`\n`
    );

    const sz = (fs.statSync(destBin).size / (1024 * 1024)).toFixed(2);
    console.log(`[built] ${pkgName}@${opts.version} (${t.binName}: ${sz} MiB)`);
    optionalDeps[pkgName] = opts.version;
    builtPlatforms.push({ pkgDir, pkgName });
  }

  // Build meta-package `sessiondex`
  const metaSrc = path.join(repoRoot, "npm", "sessiondex");
  const metaDir = path.join(opts.outDir, "sessiondex");
  fs.cpSync(metaSrc, metaDir, { recursive: true });
  fs.chmodSync(path.join(metaDir, "bin", "sessiondex.js"), 0o755);
  fs.copyFileSync(readmePath, path.join(metaDir, "README.md"));
  fs.copyFileSync(licensePath, path.join(metaDir, "LICENSE"));

  const metaPkg = JSON.parse(fs.readFileSync(path.join(metaDir, "package.json"), "utf8"));
  metaPkg.version = opts.version;
  metaPkg.optionalDependencies = Object.fromEntries(
    Object.entries(optionalDeps).sort(([a], [b]) => a.localeCompare(b))
  );
  metaPkg.publishConfig = {
    registry: opts.registry,
    access: "public",
  };
  fs.writeFileSync(path.join(metaDir, "package.json"), JSON.stringify(metaPkg, null, 2) + "\n");
  console.log(`[built] ${metaPkg.name}@${opts.version} -> ${metaDir}`);

  if (opts.publish) {
    for (const p of builtPlatforms) {
      publishDir(p.pkgDir, p.pkgName, opts.version, opts);
    }
    publishDir(metaDir, metaPkg.name, opts.version, opts);
  }
}

main();
