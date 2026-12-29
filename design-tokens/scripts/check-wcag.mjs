#!/usr/bin/env node
// Pure Node 24 ESM WCAG 2.2 sRGB contrast & alpha-compositing CI gate.
// Zero external dependencies.

import { dirname, resolve } from "node:path";
import { fileURLToPath } from "node:url";
import {
  formatCssColor,
  loadAndValidateTokens,
  SUPPORTED_PRODUCTS,
} from "./generate-tokens.mjs";

const __dirname = dirname(fileURLToPath(import.meta.url));
const DEFAULT_TOKENS_PATH = resolve(__dirname, "../tokens.json");

export const WCAG_TEXT_MIN = 4.5;
export const WCAG_UI_MIN = 3.0;

/**
 * WCAG 2.2 sRGB channel linearization (IEC 61966-2-1 threshold 0.04045).
 */
export function srgbChannelToLinear(channel) {
  return channel <= 0.04045 ? channel / 12.92 : ((channel + 0.055) / 1.055) ** 2.4;
}

/**
 * Relative luminance for an opaque sRGB [r, g, b] triple in [0, 1].
 */
export function relativeLuminance(components) {
  const [r, g, b] = components;
  return (
    0.2126 * srgbChannelToLinear(r) +
    0.7152 * srgbChannelToLinear(g) +
    0.0722 * srgbChannelToLinear(b)
  );
}

/**
 * Porter-Duff source-over compositing in sRGB space.
 * fg and bg are objects { components: [r, g, b], alpha: number }.
 */
export function compositeOver(fg, bg) {
  const fa = fg.alpha ?? 1;
  const ba = bg.alpha ?? 1;
  const outAlpha = fa + ba * (1 - fa);
  if (outAlpha === 0) {
    return { colorSpace: "srgb", components: [0, 0, 0], alpha: 0, hex: "#000000" };
  }
  const components = [0, 1, 2].map(
    (i) => (fg.components[i] * fa + bg.components[i] * ba * (1 - fa)) / outAlpha,
  );
  const part = (u) => Math.round(u * 255).toString(16).padStart(2, "0").toUpperCase();
  const hex = `#${part(components[0])}${part(components[1])}${part(components[2])}`;
  return {
    colorSpace: "srgb",
    components,
    alpha: outAlpha,
    hex,
  };
}

/**
 * Computes WCAG 2.2 contrast ratio between foreground and background colors.
 * Translucent backgrounds are first composited over `baseSurface` (default opaque white),
 * and translucent foregrounds are then composited over the resolved opaque background.
 */
export function contrastRatio(fgColor, bgColor, baseSurface = null) {
  const fallbackBase = baseSurface ?? {
    colorSpace: "srgb",
    components: [1, 1, 1],
    alpha: 1,
    hex: "#FFFFFF",
  };
  const opaqueBg = (bgColor.alpha ?? 1) < 1 ? compositeOver(bgColor, fallbackBase) : bgColor;
  const opaqueFg = (fgColor.alpha ?? 1) < 1 ? compositeOver(fgColor, opaqueBg) : fgColor;

  const l1 = relativeLuminance(opaqueFg.components);
  const l2 = relativeLuminance(opaqueBg.components);
  return (Math.max(l1, l2) + 0.05) / (Math.min(l1, l2) + 0.05);
}

function resolveColor(resolved, dotPath) {
  const entry = resolved.get(dotPath);
  if (!entry || entry.$type !== "color") {
    throw new Error(`Missing color token "${dotPath}" during WCAG audit.`);
  }
  return entry.value;
}

export function buildContrastChecks(doc, resolved, products = SUPPORTED_PRODUCTS) {
  const checks = [];
  const modes = ["light", "dark"];
  const neutralSurfaces = ["bg.surface", "bg.canvas", "bg.elevated", "bg.subtle"];

  const pushCheck = ({ mode, scope, pair, category, fgPath, bgPath, minRatio }) => {
    const fg = resolveColor(resolved, fgPath);
    const bg = resolveColor(resolved, bgPath);
    const baseSurface = resolveColor(resolved, `semantic.color.${mode}.bg.canvas`);
    const ratio = contrastRatio(fg, bg, baseSurface);
    checks.push({
      mode,
      scope,
      pair,
      category,
      fgPath,
      bgPath,
      fgDisplay: formatCssColor(fg),
      bgDisplay: formatCssColor(bg),
      ratio,
      minRatio,
      pass: ratio >= minRatio,
    });
  };

  for (const mode of modes) {
    const sem = (sub) => `semantic.color.${mode}.${sub}`;

    // 1. Neutral text hierarchy on all 4 neutral surfaces
    for (const textKey of ["text.primary", "text.secondary", "text.tertiary"]) {
      for (const bgKey of neutralSurfaces) {
        pushCheck({
          mode,
          scope: "shared",
          pair: `${textKey} on ${bgKey}`,
          category: "text",
          fgPath: sem(textKey),
          bgPath: sem(bgKey),
          minRatio: WCAG_TEXT_MIN,
        });
      }
    }

    // 2. Necessary non-text UI control boundaries (WCAG 2.2 SC 1.4.11 >= 3.0:1)
    for (const bgKey of neutralSurfaces) {
      pushCheck({
        mode,
        scope: "shared",
        pair: `border.strong on ${bgKey}`,
        category: "ui-boundary",
        fgPath: sem("border.strong"),
        bgPath: sem(bgKey),
        minRatio: WCAG_UI_MIN,
      });
    }

    // 3. Semantic status colors on all neutral surfaces and soft surfaces
    const statusSoftPairs = [
      ["status.success", "status.successSoft"],
      ["status.warning", "status.warningSoft"],
      ["status.danger", "status.dangerSoft"],
      ["status.info", "status.infoSoft"],
    ];
    for (const [fgKey, softKey] of statusSoftPairs) {
      for (const bgKey of [...neutralSurfaces, softKey]) {
        pushCheck({
          mode,
          scope: "shared",
          pair: `${fgKey} on ${bgKey}`,
          category: "text",
          fgPath: sem(fgKey),
          bgPath: sem(bgKey),
          minRatio: WCAG_TEXT_MIN,
        });
      }
    }

    // Solid semantic badges & destructive fill buttons
    pushCheck({
      mode,
      scope: "shared",
      pair: "status.warningBadgeFg on status.warningBadgeBg",
      category: "text",
      fgPath: sem("status.warningBadgeFg"),
      bgPath: sem("status.warningBadgeBg"),
      minRatio: WCAG_TEXT_MIN,
    });
    pushCheck({
      mode,
      scope: "shared",
      pair: "text.onFill on status.dangerFill",
      category: "text",
      fgPath: sem("text.onFill"),
      bgPath: sem("status.dangerFill"),
      minRatio: WCAG_TEXT_MIN,
    });

    // 4. Per-product brand, focus outline, and domain tokens
    for (const product of products) {
      const prod = (sub) => `products.${product}.color.${mode}.${sub}`;

      for (const bgKey of neutralSurfaces) {
        pushCheck({
          mode,
          scope: product,
          pair: `brand.accent on ${bgKey}`,
          category: "text",
          fgPath: prod("brand.accent"),
          bgPath: sem(bgKey),
          minRatio: WCAG_TEXT_MIN,
        });
        pushCheck({
          mode,
          scope: product,
          pair: `border.focus on ${bgKey}`,
          category: "ui-boundary",
          fgPath: prod("border.focus"),
          bgPath: sem(bgKey),
          minRatio: WCAG_UI_MIN,
        });
      }

      pushCheck({
        mode,
        scope: product,
        pair: "brand.accent on brand.soft",
        category: "text",
        fgPath: prod("brand.accent"),
        bgPath: prod("brand.soft"),
        minRatio: WCAG_TEXT_MIN,
      });

      for (const fillKey of ["brand.fill", "brand.hover"]) {
        pushCheck({
          mode,
          scope: product,
          pair: `text.onFill on ${fillKey}`,
          category: "text",
          fgPath: sem("text.onFill"),
          bgPath: prod(fillKey),
          minRatio: WCAG_TEXT_MIN,
        });
      }

      if (product === "lifelog") {
        for (const [fgKey, softKey] of [
          ["domain.audio", "domain.audioSoft"],
          ["domain.places", "domain.placesSoft"],
          ["domain.health", "domain.healthSoft"],
        ]) {
          for (const bgKey of neutralSurfaces) {
            pushCheck({
              mode,
              scope: product,
              pair: `${fgKey} on ${bgKey}`,
              category: "text",
              fgPath: prod(fgKey),
              bgPath: sem(bgKey),
              minRatio: WCAG_TEXT_MIN,
            });
          }
          pushCheck({
            mode,
            scope: product,
            pair: `${fgKey} on ${softKey}`,
            category: "text",
            fgPath: prod(fgKey),
            bgPath: prod(softKey),
            minRatio: WCAG_TEXT_MIN,
          });
        }
      } else if (product === "letterroost") {
        for (const bgKey of neutralSurfaces) {
          pushCheck({
            mode,
            scope: product,
            pair: `domain.star on ${bgKey}`,
            category: "text",
            fgPath: prod("domain.star"),
            bgPath: sem(bgKey),
            minRatio: WCAG_TEXT_MIN,
          });
          pushCheck({
            mode,
            scope: product,
            pair: `domain.starIcon on ${bgKey}`,
            category: "ui-boundary",
            fgPath: prod("domain.starIcon"),
            bgPath: sem(bgKey),
            minRatio: WCAG_UI_MIN,
          });
        }
        for (const [fgKey, softKey] of [
          ["domain.collect", "domain.collectSoft"],
          ["domain.ai", "domain.aiSoft"],
        ]) {
          for (const bgKey of neutralSurfaces) {
            pushCheck({
              mode,
              scope: product,
              pair: `${fgKey} on ${bgKey}`,
              category: "text",
              fgPath: prod(fgKey),
              bgPath: sem(bgKey),
              minRatio: WCAG_TEXT_MIN,
            });
          }
          pushCheck({
            mode,
            scope: product,
            pair: `${fgKey} on ${softKey}`,
            category: "text",
            fgPath: prod(fgKey),
            bgPath: prod(softKey),
            minRatio: WCAG_TEXT_MIN,
          });
        }
        pushCheck({
          mode,
          scope: product,
          pair: "text.onFill on domain.archive",
          category: "text",
          fgPath: sem("text.onFill"),
          bgPath: prod("domain.archive"),
          minRatio: WCAG_TEXT_MIN,
        });
        const domainNode = doc.products.letterroost.color[mode].domain ?? {};
        for (let i = 0; Object.prototype.hasOwnProperty.call(domainNode, `avatar${i}Bg`); i += 1) {
          pushCheck({
            mode,
            scope: product,
            pair: `domain.avatar${i}Fg on domain.avatar${i}Bg`,
            category: "text",
            fgPath: prod(`domain.avatar${i}Fg`),
            bgPath: prod(`domain.avatar${i}Bg`),
            minRatio: WCAG_TEXT_MIN,
          });
        }
      } else if (product === "ledger") {
        for (const [fgKey, softKey] of [
          ["domain.refund", "domain.refundSoft"],
          ["domain.asset", "domain.assetSoft"],
        ]) {
          for (const bgKey of neutralSurfaces) {
            pushCheck({
              mode,
              scope: product,
              pair: `${fgKey} on ${bgKey}`,
              category: "text",
              fgPath: prod(fgKey),
              bgPath: sem(bgKey),
              minRatio: WCAG_TEXT_MIN,
            });
          }
          pushCheck({
            mode,
            scope: product,
            pair: `${fgKey} on ${softKey}`,
            category: "text",
            fgPath: prod(fgKey),
            bgPath: prod(softKey),
            minRatio: WCAG_TEXT_MIN,
          });
        }
        for (const bgKey of neutralSurfaces) {
          pushCheck({
            mode,
            scope: product,
            pair: `domain.expense on ${bgKey}`,
            category: "text",
            fgPath: prod("domain.expense"),
            bgPath: sem(bgKey),
            minRatio: WCAG_TEXT_MIN,
          });
        }
      }
    }
  }

  return checks;
}

export function evaluateWcag(tokensPath = DEFAULT_TOKENS_PATH, products = SUPPORTED_PRODUCTS) {
  const { doc, resolved } = loadAndValidateTokens(tokensPath);
  const checks = buildContrastChecks(doc, resolved, products);
  const failures = checks.filter((c) => !c.pass);
  const textChecks = checks.filter((c) => c.category === "text");
  const uiChecks = checks.filter((c) => c.category === "ui-boundary");

  const minText = textChecks.reduce((acc, c) => (c.ratio < acc.ratio ? c : acc), textChecks[0]);
  const minUi = uiChecks.reduce((acc, c) => (c.ratio < acc.ratio ? c : acc), uiChecks[0]);

  return {
    ok: failures.length === 0,
    total: checks.length,
    passed: checks.length - failures.length,
    failed: failures.length,
    minText,
    minUi,
    checks,
    failures,
  };
}

export function formatReport(result, { quiet = false } = {}) {
  const lines = [];

  if (!quiet) {
    const header = [
      "MODE".padEnd(6),
      "SCOPE".padEnd(12),
      "TYPE".padEnd(12),
      "PAIR".padEnd(46),
      "FG".padEnd(10),
      "BG".padEnd(10),
      "RATIO".padStart(7),
      "MIN".padStart(6),
      "STATUS",
    ].join(" ");
    lines.push(header);
    lines.push("-".repeat(header.length));

    for (const c of result.checks) {
      lines.push(
        [
          c.mode.padEnd(6),
          c.scope.padEnd(12),
          c.category.padEnd(12),
          c.pair.padEnd(46),
          c.fgDisplay.padEnd(10),
          c.bgDisplay.padEnd(10),
          `${c.ratio.toFixed(2)}:1`.padStart(7),
          `${c.minRatio.toFixed(1)}:1`.padStart(6),
          c.pass ? "PASS" : "FAIL",
        ].join(" "),
      );
    }
    lines.push("");
  }

  lines.push(
    `WCAG 2.2 Summary: ${result.passed}/${result.total} passed, ${result.failed} failed.`,
  );
  if (result.minText) {
    lines.push(
      `  Lowest text contrast:        ${result.minText.ratio.toFixed(2)}:1 (${result.minText.mode} ${result.minText.scope}: ${result.minText.pair}, min >= ${WCAG_TEXT_MIN.toFixed(1)}:1)`,
    );
  }
  if (result.minUi) {
    lines.push(
      `  Lowest UI boundary contrast: ${result.minUi.ratio.toFixed(2)}:1 (${result.minUi.mode} ${result.minUi.scope}: ${result.minUi.pair}, min >= ${WCAG_UI_MIN.toFixed(1)}:1)`,
    );
  }
  if (result.failures.length > 0) {
    lines.push("  Failures:");
    for (const f of result.failures) {
      lines.push(
        `    - [${f.mode}/${f.scope}] ${f.pair}: ${f.ratio.toFixed(2)}:1 < ${f.minRatio.toFixed(1)}:1 (${f.fgDisplay} on ${f.bgDisplay})`,
      );
    }
  }
  return lines.join("\n");
}

function parseCliArgs(argv) {
  const opts = {
    tokensPath: DEFAULT_TOKENS_PATH,
    product: "all",
    json: false,
    quiet: false,
    help: false,
  };

  for (let i = 0; i < argv.length; i += 1) {
    const arg = argv[i];
    if (arg === "--help" || arg === "-h") {
      opts.help = true;
    } else if (arg === "--tokens") {
      opts.tokensPath = resolve(argv[++i] ?? "");
    } else if (arg === "--product") {
      opts.product = argv[++i] ?? "";
    } else if (arg === "--json") {
      opts.json = true;
    } else if (arg === "--quiet" || arg === "-q") {
      opts.quiet = true;
    } else {
      throw new Error(`Unknown argument: ${arg}`);
    }
  }
  return opts;
}

function printUsage() {
  console.log(
    [
      "Usage: node check-wcag.mjs [options]",
      "",
      "Options:",
      "  --tokens <path>   Path to W3C DTCG 2025.10 tokens.json (default: ../tokens.json)",
      "  --product <name>  lifelog | letterroost | ledger | all (default: all)",
      "  --json            Emit JSON result",
      "  -q, --quiet       Print summary only (full failures still shown on error)",
      "  -h, --help        Show this help message",
    ].join("\n"),
  );
}

function main() {
  const opts = parseCliArgs(process.argv.slice(2));
  if (opts.help) {
    printUsage();
    return;
  }

  const products =
    opts.product === "all"
      ? SUPPORTED_PRODUCTS
      : SUPPORTED_PRODUCTS.includes(opts.product)
        ? [opts.product]
        : null;
  if (!products) {
    throw new Error(`Invalid --product "${opts.product}". Expected lifelog|letterroost|ledger|all.`);
  }

  const result = evaluateWcag(opts.tokensPath, products);
  if (opts.json) {
    console.log(JSON.stringify(result, null, 2));
  } else {
    console.log(formatReport(result, { quiet: opts.quiet }));
  }

  if (!result.ok) {
    process.exitCode = 1;
  }
}

const isEntrypoint = process.argv[1] && resolve(process.argv[1]) === fileURLToPath(import.meta.url);
if (isEntrypoint) {
  try {
    main();
  } catch (error) {
    console.error(`ERROR: ${error instanceof Error ? error.message : String(error)}`);
    process.exitCode = 1;
  }
}
