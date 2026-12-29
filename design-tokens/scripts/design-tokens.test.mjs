import assert from "node:assert/strict";
import { spawnSync } from "node:child_process";
import { mkdirSync, mkdtempSync, readFileSync, rmSync, writeFileSync } from "node:fs";
import { tmpdir } from "node:os";
import { dirname, join, resolve } from "node:path";
import { test } from "node:test";
import { fileURLToPath } from "node:url";

import {
  buildProductArtifacts,
  loadAndValidateTokens,
  SUPPORTED_PRODUCTS,
  validateTokenDocument,
  writeOrCheckArtifacts,
} from "./generate-tokens.mjs";
import {
  compositeOver,
  contrastRatio,
  evaluateWcag,
  WCAG_TEXT_MIN,
  WCAG_UI_MIN,
} from "./check-wcag.mjs";

const __dirname = dirname(fileURLToPath(import.meta.url));
const PACKAGE_DIR = resolve(__dirname, "..");
const TOKENS_PATH = join(PACKAGE_DIR, "tokens.json");
const GENERATE_SCRIPT = join(__dirname, "generate-tokens.mjs");
const WCAG_SCRIPT = join(__dirname, "check-wcag.mjs");

function hexColor(hex, alpha = 1) {
  const clean = hex.replace("#", "");
  return {
    colorSpace: "srgb",
    components: [
      parseInt(clean.slice(0, 2), 16) / 255,
      parseInt(clean.slice(2, 4), 16) / 255,
      parseInt(clean.slice(4, 6), 16) / 255,
    ],
    alpha,
    hex: `#${clean.toUpperCase()}`,
  };
}

function cloneTokensDoc() {
  return JSON.parse(readFileSync(TOKENS_PATH, "utf8"));
}

test("canonical tokens.json validates cleanly under W3C DTCG 2025.10 rules and resolves multi-hop aliases", () => {
  const { resolved } = loadAndValidateTokens(TOKENS_PATH);
  assert.equal(resolved.get("semantic.color.light.border.strong").value.hex, "#818B9A");
  assert.equal(resolved.get("semantic.color.dark.border.strong").value.hex, "#6B7483");
  assert.equal(resolved.get("semantic.color.dark.bg.canvas").value.hex, "#14161A");
  assert.equal(resolved.get("semantic.color.dark.bg.surface").value.hex, "#1C1F25");
  assert.equal(resolved.get("semantic.color.dark.bg.elevated").value.hex, "#242830");
  assert.equal(resolved.get("semantic.color.dark.bg.subtle").value.hex, "#20242B");
  // Multi-hop alias: ledger.domain.asset -> ledger.brand.accent -> primitive.brand.ledger.accentLight
  assert.equal(resolved.get("products.ledger.color.light.domain.asset").value.hex, "#204D88");
  assert.equal(resolved.get("products.ledger.color.dark.domain.asset").value.hex, "#74A8F0");
  assert.equal(resolved.get("products.ledger.color.light.domain.expense").value.hex, "#14181F");
  assert.equal(resolved.get("radius.xl").value.value, 14);
  assert.equal(resolved.get("space.4").value.value, 16);
});

test("validator rejects circular references, missing targets, hex mismatch, and light/dark asymmetry", () => {
  // 1. Direct/mutual cycle
  const cycleDoc = cloneTokensDoc();
  cycleDoc.products.ledger.color.light.brand.accent.$value = "{products.ledger.color.light.border.focus}";
  assert.throws(() => validateTokenDocument(cycleDoc), /Circular token reference detected/);

  // 2. Missing reference target
  const missingDoc = cloneTokensDoc();
  missingDoc.semantic.color.light.bg.canvas.$value = "{primitive.neutral.doesNotExist}";
  assert.throws(() => validateTokenDocument(missingDoc), /Unresolved token reference/);

  // 3. Hex vs components mismatch
  const mismatchDoc = cloneTokensDoc();
  mismatchDoc.primitive.neutral.white.$value.hex = "#000000";
  assert.throws(() => validateTokenDocument(mismatchDoc), /disagrees with sRGB components/);

  // 4. Light/Dark symmetry mismatch
  const asymmetricDoc = cloneTokensDoc();
  delete asymmetricDoc.semantic.color.dark.status.warningBadgeFg;
  assert.throws(() => validateTokenDocument(asymmetricDoc), /Mode key asymmetry in semantic\.color/);

  // 5. Product Light/Dark symmetry mismatch
  const prodAsymmetricDoc = cloneTokensDoc();
  delete prodAsymmetricDoc.products.ledger.color.dark.domain.refundSoft;
  assert.throws(() => validateTokenDocument(prodAsymmetricDoc), /Mode key asymmetry in products\.ledger\.color/);
});

test("generator produces CSS, Swift, and Xcode ColorSets with clean --check drift detection", (t) => {
  const dir = mkdtempSync(join(tmpdir(), "dtcg-gen-"));
  t.after(() => rmSync(dir, { recursive: true, force: true }));

  const gen = spawnSync(
    process.execPath,
    [GENERATE_SCRIPT, "--tokens", TOKENS_PATH, "--product", "all", "--out", dir],
    { encoding: "utf8" },
  );
  assert.equal(gen.status, 0, gen.stderr);

  // Verify CSS structure & Swift 6 Sendable interface & ColorSet structure for all 3 products
  for (const product of SUPPORTED_PRODUCTS) {
    const css = readFileSync(join(dir, product, "tokens.css"), "utf8");
    assert.match(css, /:root \{/);
    assert.match(css, /@media \(prefers-color-scheme: dark\)/);
    assert.match(css, /:root:not\(\[data-theme="light"\]\)/);
    assert.match(css, /:root\[data-theme="dark"\]/);
    assert.match(css, /@supports \(color: light-dark\(white, black\)\)/);
    assert.match(css, /--ds-border-strong: #818B9A;/);
    assert.match(css, /--ds-border-strong: #6B7483;/);
    assert.match(css, /--ds-bg-scrim: rgba\(20, 24, 31, 0\.36\);/);
    assert.match(css, /--ds-radius-xl: 14px;/);
    assert.match(css, /--ds-space-6: 24px;/);

    const swift = readFileSync(join(dir, product, "DesignTokens.swift"), "utf8");
    assert.match(swift, /public enum AppearanceMode: String, CaseIterable, Identifiable, Sendable/);
    assert.match(swift, /public enum DesignTokens: Sendable/);
    assert.match(swift, /bundle: \.designBundle/);
    assert.match(swift, /public static let borderStrong\s+= Color\("borderStrong", bundle: \.designBundle\)/);
    assert.match(swift, /public enum Spacing: Sendable/);
    assert.match(swift, /public enum Radius: Sendable/);
    assert.match(swift, /typealias .*Theme = DesignTokens/);

    const colorSet = JSON.parse(
      readFileSync(join(dir, product, "Colors.xcassets/borderStrong.colorset/Contents.json"), "utf8"),
    );
    assert.equal(colorSet.colors.length, 2);
    assert.equal(colorSet.colors[0].color["color-space"], "srgb");
    assert.equal(colorSet.colors[1].appearances[0].value, "dark");
    assert.equal(colorSet.colors[0].color.components.alpha, "1.0000");
  }

  // Freshly generated output passes --check
  const okCheck = spawnSync(
    process.execPath,
    [GENERATE_SCRIPT, "--tokens", TOKENS_PATH, "--product", "all", "--out", dir, "--check"],
    { encoding: "utf8" },
  );
  assert.equal(okCheck.status, 0, okCheck.stderr);

  // Tamper CSS -> --check fails
  const ledgerCssPath = join(dir, "ledger", "tokens.css");
  const originalCss = readFileSync(ledgerCssPath, "utf8");
  writeFileSync(ledgerCssPath, originalCss.replace("#818B9A", "#CBD2DC"), "utf8");
  const cssDrift = spawnSync(
    process.execPath,
    [GENERATE_SCRIPT, "--tokens", TOKENS_PATH, "--product", "all", "--out", dir, "--check"],
    { encoding: "utf8" },
  );
  assert.equal(cssDrift.status, 1);
  assert.match(cssDrift.stderr, /\[ledger\] DRIFT: tokens\.css/);
  writeFileSync(ledgerCssPath, originalCss, "utf8");

  // Add a stale colorset -> --check fails
  const staleDir = join(dir, "ledger", "Colors.xcassets", "obsoleteToken.colorset");
  mkdirSync(staleDir, { recursive: true });
  writeFileSync(join(staleDir, "Contents.json"), "{}\n", "utf8");
  const staleDrift = spawnSync(
    process.execPath,
    [GENERATE_SCRIPT, "--tokens", TOKENS_PATH, "--product", "all", "--out", dir, "--check"],
    { encoding: "utf8" },
  );
  assert.equal(staleDrift.status, 1);
  assert.match(staleDrift.stderr, /STALE: Colors\.xcassets\/obsoleteToken\.colorset\/Contents\.json/);
});

test("WCAG 2.2 luminance, alpha compositing, and boundary gate catch regressions accurately", (t) => {
  // Exact black/white anchor
  assert.equal(Number(contrastRatio(hexColor("#FFFFFF"), hexColor("#000000")).toFixed(2)), 21.0);

  // Pre-calibration border.strong regressions must fall below 3.0
  const oldLight = contrastRatio(hexColor("#CBD2DC"), hexColor("#FFFFFF"));
  const oldDark = contrastRatio(hexColor("#3D4452"), hexColor("#1C1F25"));
  assert.equal(Number(oldLight.toFixed(2)), 1.52);
  assert.equal(Number(oldDark.toFixed(2)), 1.69);
  assert.ok(oldLight < WCAG_UI_MIN);
  assert.ok(oldDark < WCAG_UI_MIN);

  // Calibrated border.strong passes >= 3.0 on every light and dark surface
  for (const bg of ["#FFFFFF", "#F6F7F9", "#F0F2F5"]) {
    assert.ok(contrastRatio(hexColor("#818B9A"), hexColor(bg)) >= WCAG_UI_MIN);
  }
  for (const bg of ["#14161A", "#1C1F25", "#242830", "#20242B"]) {
    assert.ok(contrastRatio(hexColor("#6B7483"), hexColor(bg)) >= WCAG_UI_MIN);
  }

  // Alpha compositing accuracy: 50% black over white = mid-gray (128,128,128)
  const composited = compositeOver(hexColor("#000000", 0.5), hexColor("#FFFFFF", 1));
  assert.equal(composited.alpha, 1);
  assert.ok(Math.abs(composited.components[0] - 0.5) < 1e-9);
  const translucentRatio = contrastRatio(hexColor("#000000", 0.5), hexColor("#FFFFFF", 1));
  assert.ok(translucentRatio > 3.9 && translucentRatio < 4.0);
  assert.ok(translucentRatio < WCAG_TEXT_MIN);

  // Full canonical tokens.json passes WCAG 2.2 gate across all products
  const report = evaluateWcag(TOKENS_PATH, SUPPORTED_PRODUCTS);
  assert.equal(report.ok, true);
  assert.equal(report.failed, 0);
  assert.ok(report.minText.ratio >= WCAG_TEXT_MIN);
  assert.ok(report.minUi.ratio >= WCAG_UI_MIN);

  // Restoring old border.strong causes check-wcag.mjs CLI to exit 1
  const dir = mkdtempSync(join(tmpdir(), "dtcg-wcag-fail-"));
  t.after(() => rmSync(dir, { recursive: true, force: true }));
  const brokenDoc = cloneTokensDoc();
  brokenDoc.primitive.neutral.borderStrongLight.$value = hexColor("#CBD2DC");
  brokenDoc.primitive.neutral.borderStrongDark.$value = hexColor("#3D4452");
  const brokenPath = join(dir, "tokens.json");
  writeFileSync(brokenPath, JSON.stringify(brokenDoc, null, 2), "utf8");

  const failedRun = spawnSync(
    process.execPath,
    [WCAG_SCRIPT, "--tokens", brokenPath, "--product", "ledger", "--quiet"],
    { encoding: "utf8" },
  );
  assert.equal(failedRun.status, 1);
  assert.match(failedRun.stdout, /border\.strong on bg\.surface/);
});

test("neutral token package contains zero private URLs, emails, or local filesystem paths", () => {
  const { doc, resolved } = loadAndValidateTokens(TOKENS_PATH);
  const forbidden = /(?:\/Users\/|\/home\/|\/data\d+\/|file:\/\/|https?:\/\/|[A-Z0-9._%+-]+@[A-Z0-9.-]+\.[A-Z]{2,})/i;
  assert.doesNotMatch(readFileSync(TOKENS_PATH, "utf8"), forbidden);
  assert.doesNotMatch(readFileSync(GENERATE_SCRIPT, "utf8"), forbidden);
  assert.doesNotMatch(readFileSync(WCAG_SCRIPT, "utf8"), forbidden);

  for (const product of SUPPORTED_PRODUCTS) {
    const artifacts = buildProductArtifacts(doc, resolved, product, "1.0.0");
    for (const [relPath, content] of artifacts.entries()) {
      assert.doesNotMatch(content, forbidden, `Forbidden external/local string leaked in ${product}/${relPath}`);
    }
  }
});

test("writeOrCheckArtifacts removes stale colorsets when regenerating", (t) => {
  const dir = mkdtempSync(join(tmpdir(), "dtcg-prune-"));
  t.after(() => rmSync(dir, { recursive: true, force: true }));
  const staleDir = join(dir, "Colors.xcassets", "legacyRemoved.colorset");
  mkdirSync(staleDir, { recursive: true });
  writeFileSync(join(staleDir, "Contents.json"), "{}\n", "utf8");

  const { doc, resolved } = loadAndValidateTokens(TOKENS_PATH);
  const artifacts = buildProductArtifacts(doc, resolved, "ledger", "1.0.0");
  writeOrCheckArtifacts(artifacts, dir, { check: false });

  const checkResult = writeOrCheckArtifacts(artifacts, dir, { check: true });
  assert.equal(checkResult.ok, true, checkResult.drifts.join("\n"));
});
