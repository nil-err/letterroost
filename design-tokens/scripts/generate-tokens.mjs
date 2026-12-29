#!/usr/bin/env node
// Pure Node 24 ESM W3C DTCG 2025.10 design token validator, generator, and drift checker.
// Zero external dependencies.

import { existsSync, mkdirSync, readdirSync, readFileSync, rmSync, writeFileSync } from "node:fs";
import { dirname, join, relative, resolve } from "node:path";
import { fileURLToPath } from "node:url";

const __dirname = dirname(fileURLToPath(import.meta.url));
const DEFAULT_TOKENS_PATH = resolve(__dirname, "../tokens.json");
const DEFAULT_VERSION_PATH = resolve(__dirname, "../VERSION");
const DEFAULT_OUT_DIR = resolve(__dirname, "../dist");

export const SUPPORTED_PRODUCTS = ["lifelog", "letterroost", "ledger"];

const PRODUCT_META = {
  lifelog: {
    displayName: "LifeLog",
    aliasHint: "public typealias LLTheme = DesignTokens",
  },
  letterroost: {
    displayName: "LetterRoost",
    aliasHint: "public typealias LRTheme = DesignTokens",
  },
  ledger: {
    displayName: "Ledger",
    aliasHint: "public typealias LedgerTheme = DesignTokens",
  },
};

const ALIAS_RE = /^\{([A-Za-z0-9_.-]+)\}$/;
const HEX6_RE = /^#[0-9A-Fa-f]{6}$/;

function isPlainObject(value) {
  return value !== null && typeof value === "object" && !Array.isArray(value);
}

function isTokenLeaf(node) {
  return isPlainObject(node) && Object.prototype.hasOwnProperty.call(node, "$value");
}

function toKebabCase(str) {
  return str
    .replace(/([a-z0-9])([A-Z])/g, "$1-$2")
    .replace(/([a-zA-Z])([0-9])/g, "$1-$2")
    .replace(/([0-9])([A-Za-z])/g, "$1-$2")
    .toLowerCase();
}

function toPascalCase(str) {
  return str.charAt(0).toUpperCase() + str.slice(1);
}

function byteFromUnit(unit) {
  return Math.round(unit * 255);
}

function hexFromRgbBytes(r, g, b) {
  const part = (n) => n.toString(16).padStart(2, "0").toUpperCase();
  return `#${part(r)}${part(g)}${part(b)}`;
}

function parseHex6(hex) {
  const clean = hex.slice(1);
  return [
    parseInt(clean.slice(0, 2), 16),
    parseInt(clean.slice(2, 4), 16),
    parseInt(clean.slice(4, 6), 16),
  ];
}

function formatAlpha(alpha) {
  return Number(alpha.toFixed(4)).toString();
}

export function formatCssColor(color) {
  const [r, g, b] = color.components.map(byteFromUnit);
  if (color.alpha === 1) {
    return color.hex;
  }
  return `rgba(${r}, ${g}, ${b}, ${formatAlpha(color.alpha)})`;
}

function formatXcodeComponent(unit) {
  return unit.toFixed(4);
}

function collectLeafTokens(root) {
  const leaves = new Map();

  function walk(node, pathParts, inheritedType) {
    if (!isPlainObject(node)) {
      throw new Error(`Invalid node at "${pathParts.join(".")}": expected object.`);
    }

    const currentType = typeof node.$type === "string" ? node.$type : inheritedType;

    if (isTokenLeaf(node)) {
      const dotPath = pathParts.join(".");
      if (!dotPath) {
        throw new Error("Root document cannot be a leaf token.");
      }
      if (!currentType) {
        throw new Error(`Token "${dotPath}" is missing required "$type".`);
      }
      leaves.set(dotPath, {
        path: dotPath,
        $type: currentType,
        $value: node.$value,
        $description: typeof node.$description === "string" ? node.$description : "",
      });
      return;
    }

    for (const [key, child] of Object.entries(node)) {
      if (key.startsWith("$")) continue;
      walk(child, [...pathParts, key], currentType);
    }
  }

  walk(root, [], undefined);
  return leaves;
}

function validateConcreteColor(path, value) {
  if (!isPlainObject(value)) {
    throw new Error(`Color token "${path}" must use a DTCG 2025.10 color object value.`);
  }
  if (value.colorSpace !== "srgb") {
    throw new Error(`Color token "${path}" has unsupported colorSpace "${String(value.colorSpace)}" (expected "srgb").`);
  }
  if (!Array.isArray(value.components) || value.components.length !== 3) {
    throw new Error(`Color token "${path}" must provide 3 sRGB numeric components.`);
  }
  for (const [idx, component] of value.components.entries()) {
    if (typeof component !== "number" || !Number.isFinite(component) || component < 0 || component > 1) {
      throw new Error(`Color token "${path}" component[${idx}] must be a finite number in [0, 1].`);
    }
  }
  const alpha = value.alpha === undefined ? 1 : value.alpha;
  if (typeof alpha !== "number" || !Number.isFinite(alpha) || alpha < 0 || alpha > 1) {
    throw new Error(`Color token "${path}" alpha must be a finite number in [0, 1].`);
  }
  const computedHex = hexFromRgbBytes(...value.components.map(byteFromUnit));
  let hex = computedHex;
  if (value.hex !== undefined) {
    if (typeof value.hex !== "string" || !HEX6_RE.test(value.hex)) {
      throw new Error(`Color token "${path}" hex "${String(value.hex)}" must be a 6-digit #RRGGBB string.`);
    }
    const [hr, hg, hb] = parseHex6(value.hex);
    const [cr, cg, cb] = value.components.map(byteFromUnit);
    if (hr !== cr || hg !== cg || hb !== cb) {
      throw new Error(
        `Color token "${path}" hex ${value.hex.toUpperCase()} disagrees with sRGB components (${computedHex}).`,
      );
    }
    hex = value.hex.toUpperCase();
  }
  return {
    colorSpace: "srgb",
    components: [...value.components],
    alpha,
    hex,
  };
}

function validateConcreteDimension(path, value) {
  if (!isPlainObject(value)) {
    throw new Error(`Dimension token "${path}" must use a DTCG 2025.10 dimension object { value, unit }.`);
  }
  if (typeof value.value !== "number" || !Number.isFinite(value.value)) {
    throw new Error(`Dimension token "${path}" value must be a finite number.`);
  }
  if (value.unit !== "px" && value.unit !== "rem") {
    throw new Error(`Dimension token "${path}" unit "${String(value.unit)}" must be "px" or "rem".`);
  }
  return {
    value: value.value,
    unit: value.unit,
  };
}

function resolveAllTokens(leaves) {
  const resolved = new Map();

  function resolveOne(dotPath, stack) {
    if (resolved.has(dotPath)) {
      return resolved.get(dotPath);
    }
    const token = leaves.get(dotPath);
    if (!token) {
      throw new Error(`Unresolved token reference "${dotPath}".`);
    }
    if (stack.includes(dotPath)) {
      const cycle = [...stack.slice(stack.indexOf(dotPath)), dotPath].join(" -> ");
      throw new Error(`Circular token reference detected: ${cycle}`);
    }

    let finalValue;
    if (typeof token.$value === "string") {
      const match = ALIAS_RE.exec(token.$value);
      if (!match) {
        throw new Error(
          `Token "${dotPath}" has invalid string "$value": "${token.$value}" (DTCG 2025.10 requires structured objects or {alias.path}).`,
        );
      }
      const targetPath = match[1];
      const target = resolveOne(targetPath, [...stack, dotPath]);
      if (target.$type !== token.$type) {
        throw new Error(
          `Type mismatch on "${dotPath}": expected "${token.$type}", referenced "${targetPath}" has "${target.$type}".`,
        );
      }
      finalValue = target.value;
    } else if (token.$type === "color") {
      finalValue = validateConcreteColor(dotPath, token.$value);
    } else if (token.$type === "dimension") {
      finalValue = validateConcreteDimension(dotPath, token.$value);
    } else {
      throw new Error(`Unsupported token $type "${token.$type}" at "${dotPath}".`);
    }

    const entry = {
      path: dotPath,
      $type: token.$type,
      value: finalValue,
      $description: token.$description,
      rawValue: token.$value,
    };
    resolved.set(dotPath, entry);
    return entry;
  }

  for (const dotPath of leaves.keys()) {
    resolveOne(dotPath, []);
  }
  return resolved;
}

function collectSubtreeLeafKeys(node, prefix = "") {
  if (!isPlainObject(node)) {
    throw new Error(`Expected object subtree at "${prefix}".`);
  }
  const keys = [];
  for (const [key, value] of Object.entries(node)) {
    if (key.startsWith("$")) continue;
    const full = prefix ? `${prefix}.${key}` : key;
    if (isTokenLeaf(value)) {
      keys.push(full);
    } else if (isPlainObject(value)) {
      keys.push(...collectSubtreeLeafKeys(value, full));
    } else {
      throw new Error(`Unexpected primitive at "${full}".`);
    }
  }
  return keys.sort();
}

function assertModeSymmetry(label, lightNode, darkNode) {
  if (!isPlainObject(lightNode) || !isPlainObject(darkNode)) {
    throw new Error(`${label} must define both "light" and "dark" mode objects.`);
  }
  const lightKeys = collectSubtreeLeafKeys(lightNode);
  const darkKeys = collectSubtreeLeafKeys(darkNode);
  const lightSet = new Set(lightKeys);
  const darkSet = new Set(darkKeys);

  const missingInDark = lightKeys.filter((k) => !darkSet.has(k));
  const missingInLight = darkKeys.filter((k) => !lightSet.has(k));

  if (missingInDark.length > 0 || missingInLight.length > 0) {
    const details = [];
    if (missingInDark.length > 0) details.push(`missing in dark: [${missingInDark.join(", ")}]`);
    if (missingInLight.length > 0) details.push(`missing in light: [${missingInLight.join(", ")}]`);
    throw new Error(`Mode key asymmetry in ${label}: ${details.join("; ")}.`);
  }
}

export function validateTokenDocument(doc) {
  if (!isPlainObject(doc)) {
    throw new Error("tokens.json root must be a JSON object.");
  }

  const leaves = collectLeafTokens(doc);
  const resolved = resolveAllTokens(leaves);

  if (!isPlainObject(doc.semantic?.color)) {
    throw new Error('tokens.json must contain "semantic.color.{light,dark}".');
  }
  assertModeSymmetry("semantic.color", doc.semantic.color.light, doc.semantic.color.dark);

  if (!isPlainObject(doc.products)) {
    throw new Error('tokens.json must contain "products".');
  }
  for (const product of SUPPORTED_PRODUCTS) {
    const productNode = doc.products[product];
    if (!isPlainObject(productNode?.color)) {
      throw new Error(`tokens.json must contain "products.${product}.color.{light,dark}".`);
    }
    assertModeSymmetry(`products.${product}.color`, productNode.color.light, productNode.color.dark);
  }

  for (const requiredRadius of ["xs", "sm", "md", "lg", "xl", "pill"]) {
    const key = `radius.${requiredRadius}`;
    if (!resolved.has(key) || resolved.get(key).$type !== "dimension") {
      throw new Error(`Missing required dimension token "${key}".`);
    }
  }
  for (const requiredSpace of ["1", "2", "3", "4", "5", "6"]) {
    const key = `space.${requiredSpace}`;
    if (!resolved.has(key) || resolved.get(key).$type !== "dimension") {
      throw new Error(`Missing required dimension token "${key}".`);
    }
  }

  return { doc, leaves, resolved };
}

export function loadAndValidateTokens(tokensPath = DEFAULT_TOKENS_PATH) {
  const raw = readFileSync(tokensPath, "utf8");
  const doc = JSON.parse(raw);
  return validateTokenDocument(doc);
}

function getResolvedColor(resolved, dotPath) {
  const entry = resolved.get(dotPath);
  if (!entry || entry.$type !== "color") {
    throw new Error(`Expected resolved color token at "${dotPath}".`);
  }
  return entry;
}

function getResolvedDimension(resolved, dotPath) {
  const entry = resolved.get(dotPath);
  if (!entry || entry.$type !== "dimension") {
    throw new Error(`Expected resolved dimension token at "${dotPath}".`);
  }
  return entry;
}

function buildProductColorTable(doc, resolved, product) {
  const entries = [];

  const addPair = (section, key, lightPath, darkPath, cssVar, swiftName, colorSetName, domainProp = null) => {
    const light = getResolvedColor(resolved, lightPath);
    const dark = getResolvedColor(resolved, darkPath);
    entries.push({
      section,
      key,
      lightPath,
      darkPath,
      cssVar,
      swiftName,
      colorSetName,
      domainProp,
      light: light.value,
      dark: dark.value,
      description: light.$description || dark.$description,
    });
  };

  for (const key of Object.keys(doc.semantic.color.light.bg).filter((k) => !k.startsWith("$"))) {
    addPair(
      "neutral",
      `bg.${key}`,
      `semantic.color.light.bg.${key}`,
      `semantic.color.dark.bg.${key}`,
      `--ds-bg-${toKebabCase(key)}`,
      `bg${toPascalCase(key)}`,
      `bg${toPascalCase(key)}`,
    );
  }

  for (const key of Object.keys(doc.semantic.color.light.text).filter((k) => !k.startsWith("$"))) {
    addPair(
      "neutral",
      `text.${key}`,
      `semantic.color.light.text.${key}`,
      `semantic.color.dark.text.${key}`,
      `--ds-text-${toKebabCase(key)}`,
      `text${toPascalCase(key)}`,
      `text${toPascalCase(key)}`,
    );
  }

  for (const key of Object.keys(doc.semantic.color.light.border).filter((k) => !k.startsWith("$"))) {
    addPair(
      "neutral",
      `border.${key}`,
      `semantic.color.light.border.${key}`,
      `semantic.color.dark.border.${key}`,
      `--ds-border-${toKebabCase(key)}`,
      `border${toPascalCase(key)}`,
      `border${toPascalCase(key)}`,
    );
  }

  addPair(
    "neutral",
    "border.focus",
    `products.${product}.color.light.border.focus`,
    `products.${product}.color.dark.border.focus`,
    "--ds-border-focus",
    "borderFocus",
    "borderFocus",
  );

  for (const key of Object.keys(doc.semantic.color.light.status).filter((k) => !k.startsWith("$"))) {
    addPair(
      "semantic",
      `status.${key}`,
      `semantic.color.light.status.${key}`,
      `semantic.color.dark.status.${key}`,
      `--ds-${toKebabCase(key)}`,
      key,
      key,
    );
  }

  const brandMap = [
    ["accent", "--ds-brand", "brand"],
    ["fill", "--ds-brand-fill", "brandFill"],
    ["hover", "--ds-brand-hover", "brandHover"],
    ["soft", "--ds-brand-soft", "brandSoft"],
  ];
  for (const [key, cssVar, swiftName] of brandMap) {
    addPair(
      "brand",
      `brand.${key}`,
      `products.${product}.color.light.brand.${key}`,
      `products.${product}.color.dark.brand.${key}`,
      cssVar,
      swiftName,
      swiftName,
    );
  }

  const domainLight = doc.products[product].color.light.domain ?? {};
  for (const key of Object.keys(domainLight).filter((k) => !k.startsWith("$"))) {
    addPair(
      "domain",
      `domain.${key}`,
      `products.${product}.color.light.domain.${key}`,
      `products.${product}.color.dark.domain.${key}`,
      `--ds-domain-${toKebabCase(key)}`,
      `Domain.${key}`,
      `domain${toPascalCase(key)}`,
      key,
    );
  }

  return entries;
}

function generateCss(doc, resolved, product, version) {
  const colors = buildProductColorTable(doc, resolved, product);
  const meta = PRODUCT_META[product];

  const radiusKeys = ["xs", "sm", "md", "lg", "xl", "pill"];
  const spaceKeys = ["1", "2", "3", "4", "5", "6"];

  const formatDim = (dotPath) => {
    const { value, unit } = getResolvedDimension(resolved, dotPath).value;
    return `${value}${unit}`;
  };

  const lines = [];
  lines.push(`/* Generated from W3C DTCG 2025.10 tokens.json (v${version}) for ${meta.displayName}. */`);
  lines.push("/* Do not edit by hand. Regenerate via generate-tokens.mjs. */");
  lines.push("");

  // 1. Default light tokens + shared layout dimensions
  lines.push(":root {");
  lines.push("  color-scheme: light;");
  lines.push("");
  lines.push("  /* Colors (Light Mode default) */");
  for (const entry of colors) {
    lines.push(`  ${entry.cssVar}: ${formatCssColor(entry.light)};`);
  }
  lines.push("");
  lines.push("  /* Corner Radius */");
  for (const key of radiusKeys) {
    lines.push(`  --ds-radius-${key}: ${formatDim(`radius.${key}`)};`);
  }
  lines.push("");
  lines.push("  /* Spacing Scale (4px baseline) */");
  for (const key of spaceKeys) {
    lines.push(`  --ds-space-${key}: ${formatDim(`space.${key}`)};`);
  }
  lines.push("}");
  lines.push("");

  // 2. Explicit light pin (keeps color-scheme crisp when OS is dark)
  lines.push(':root[data-theme="light"] {');
  lines.push("  color-scheme: light;");
  lines.push("}");
  lines.push("");

  // 3. System dark fallback (when not pinned to light)
  lines.push("@media (prefers-color-scheme: dark) {");
  lines.push('  :root:not([data-theme="light"]) {');
  lines.push("    color-scheme: dark;");
  for (const entry of colors) {
    lines.push(`    ${entry.cssVar}: ${formatCssColor(entry.dark)};`);
  }
  lines.push("  }");
  lines.push("}");
  lines.push("");

  // 4. Explicit dark override fallback
  lines.push(':root[data-theme="dark"] {');
  lines.push("  color-scheme: dark;");
  for (const entry of colors) {
    lines.push(`  ${entry.cssVar}: ${formatCssColor(entry.dark)};`);
  }
  lines.push("}");
  lines.push("");

  // 5. Progressive enhancement via CSS Color 5 light-dark()
  lines.push("@supports (color: light-dark(white, black)) {");
  lines.push('  :root:not([data-theme="light"]):not([data-theme="dark"]) {');
  lines.push("    color-scheme: light dark;");
  lines.push("  }");
  lines.push('  :root[data-theme="light"] {');
  lines.push("    color-scheme: light;");
  lines.push("  }");
  lines.push('  :root[data-theme="dark"] {');
  lines.push("    color-scheme: dark;");
  lines.push("  }");
  lines.push("  :root,");
  lines.push('  :root:not([data-theme="light"]),');
  lines.push('  :root[data-theme="light"],');
  lines.push('  :root[data-theme="dark"] {');
  for (const entry of colors) {
    lines.push(`    ${entry.cssVar}: light-dark(${formatCssColor(entry.light)}, ${formatCssColor(entry.dark)});`);
  }
  lines.push("  }");
  lines.push("}");
  lines.push("");

  return lines.join("\n");
}

function generateSwift(doc, resolved, product, version) {
  const colors = buildProductColorTable(doc, resolved, product);
  const meta = PRODUCT_META[product];

  const neutralColors = colors.filter((c) => c.section === "neutral");
  const semanticColors = colors.filter((c) => c.section === "semantic");
  const brandColors = colors.filter((c) => c.section === "brand");
  const domainColors = colors.filter((c) => c.section === "domain");

  const padLet = (items, getName) => {
    const maxLen = Math.max(...items.map((item) => getName(item).length));
    return items.map((item) => {
      const name = getName(item);
      const pad = " ".repeat(maxLen - name.length);
      return `  public static let ${name}${pad} = Color("${item.colorSetName}", bundle: .designBundle)`;
    });
  };

  const spaceVal = (k) => getResolvedDimension(resolved, `space.${k}`).value.value;
  const radiusVal = (k) => getResolvedDimension(resolved, `radius.${k}`).value.value;

  const lines = [];
  lines.push(`// Generated from W3C DTCG 2025.10 tokens.json (v${version}) for ${meta.displayName}.`);
  lines.push("// Do not edit by hand. Regenerate via generate-tokens.mjs.");
  lines.push("// Swift 6 strict concurrency ready (all namespaces and constants are Sendable).");
  lines.push("");
  lines.push("import SwiftUI");
  lines.push("");
  lines.push("private extension Bundle {");
  lines.push("  static var designBundle: Bundle {");
  lines.push("    #if SWIFT_PACKAGE");
  lines.push("    return .module");
  lines.push("    #else");
  lines.push("    return .main");
  lines.push("    #endif");
  lines.push("  }");
  lines.push("}");
  lines.push("");
  lines.push("public enum AppearanceMode: String, CaseIterable, Identifiable, Sendable {");
  lines.push("  case system, light, dark");
  lines.push("");
  lines.push("  public var id: String { rawValue }");
  lines.push("");
  lines.push("  public var label: String {");
  lines.push("    switch self {");
  lines.push('    case .system: return "跟随系统"');
  lines.push('    case .light:  return "浅色"');
  lines.push('    case .dark:   return "深色"');
  lines.push("    }");
  lines.push("  }");
  lines.push("");
  lines.push("  public var colorScheme: ColorScheme? {");
  lines.push("    switch self {");
  lines.push("    case .system: return nil");
  lines.push("    case .light:  return .light");
  lines.push("    case .dark:   return .dark");
  lines.push("    }");
  lines.push("  }");
  lines.push("}");
  lines.push("");
  lines.push("public enum DesignTokens: Sendable {");
  lines.push(`  public static let version = "${version}"`);
  lines.push(`  public static let product = "${product}"`);
  lines.push("");
  lines.push("  // MARK: - 1. Neutral Surfaces, Text & Borders (Light + Soft Charcoal Dark)");
  lines.push(...padLet(neutralColors, (c) => c.swiftName));
  lines.push("");
  lines.push("  // MARK: - 2. Shared Semantic Status Colors");
  lines.push(...padLet(semanticColors, (c) => c.swiftName));
  lines.push("");
  lines.push(`  // MARK: - 3. ${meta.displayName} Brand Scale`);
  lines.push(...padLet(brandColors, (c) => c.swiftName));
  lines.push("");

  if (domainColors.length > 0) {
    lines.push(`  // MARK: - 4. ${meta.displayName} Domain Extension Colors`);
    lines.push("  public enum Domain: Sendable {");
    const nonAvatarDomain = domainColors.filter((c) => !/^avatar\d+(Bg|Fg)$/.test(c.domainProp));
    const avatarDomain = domainColors.filter((c) => /^avatar\d+(Bg|Fg)$/.test(c.domainProp));

    if (nonAvatarDomain.length > 0) {
      const maxLen = Math.max(...nonAvatarDomain.map((c) => c.domainProp.length));
      for (const item of nonAvatarDomain) {
        const pad = " ".repeat(maxLen - item.domainProp.length);
        lines.push(`    public static let ${item.domainProp}${pad} = Color("${item.colorSetName}", bundle: .designBundle)`);
      }
    }

    if (avatarDomain.length > 0) {
      const maxIndex = Math.max(
        ...avatarDomain.map((c) => Number(/^avatar(\d+)(Bg|Fg)$/.exec(c.domainProp)[1])),
      );
      if (nonAvatarDomain.length > 0) lines.push("");
      lines.push("    public struct AvatarPair: Sendable {");
      lines.push("      public let background: Color");
      lines.push("      public let foreground: Color");
      lines.push("");
      lines.push("      public init(background: Color, foreground: Color) {");
      lines.push("        self.background = background");
      lines.push("        self.foreground = foreground");
      lines.push("      }");
      lines.push("    }");
      lines.push("");
      lines.push("    public static let avatarPalette: [AvatarPair] = [");
      for (let i = 0; i <= maxIndex; i += 1) {
        const comma = i === maxIndex ? "" : ",";
        lines.push(
          `      AvatarPair(background: Color("domainAvatar${i}Bg", bundle: .designBundle), foreground: Color("domainAvatar${i}Fg", bundle: .designBundle))${comma}`,
        );
      }
      lines.push("    ]");
    }

    lines.push("  }");
    lines.push("");
  }

  lines.push("  // MARK: - 5. Spacing (4pt baseline)");
  lines.push("  public enum Spacing: Sendable {");
  lines.push(`    public static let xs: CGFloat  = ${spaceVal("1")}`);
  lines.push(`    public static let sm: CGFloat  = ${spaceVal("2")}`);
  lines.push(`    public static let md: CGFloat  = ${spaceVal("3")}`);
  lines.push(`    public static let lg: CGFloat  = ${spaceVal("4")}`);
  lines.push(`    public static let xl: CGFloat  = ${spaceVal("5")}`);
  lines.push(`    public static let xxl: CGFloat = ${spaceVal("6")}`);
  lines.push("  }");
  lines.push("");
  lines.push("  // MARK: - 6. Corner Radius (use RoundedRectangle(cornerRadius: ..., style: .continuous))");
  lines.push("  public enum Radius: Sendable {");
  lines.push(`    public static let xs: CGFloat      = ${radiusVal("xs")}`);
  lines.push(`    public static let control: CGFloat = ${radiusVal("sm")}`);
  lines.push(`    public static let banner: CGFloat  = ${radiusVal("md")}`);
  lines.push(`    public static let card: CGFloat    = ${radiusVal("lg")}`);
  lines.push(`    public static let sheet: CGFloat   = ${radiusVal("xl")}`);
  lines.push(`    public static let pill: CGFloat    = ${radiusVal("pill")}`);
  lines.push("  }");
  lines.push("}");
  lines.push("");
  lines.push(`// Smooth migration product alias example: ${meta.aliasHint}`);
  lines.push("");

  return lines.join("\n");
}

function makeColorSetJson(lightColor, darkColor) {
  const makeEntry = (color, isDark) => {
    const entry = {};
    if (isDark) {
      entry.appearances = [
        {
          appearance: "luminosity",
          value: "dark",
        },
      ];
    }
    entry.color = {
      "color-space": "srgb",
      components: {
        alpha: formatXcodeComponent(color.alpha),
        blue: formatXcodeComponent(color.components[2]),
        green: formatXcodeComponent(color.components[1]),
        red: formatXcodeComponent(color.components[0]),
      },
    };
    entry.idiom = "universal";
    return entry;
  };

  return (
    JSON.stringify(
      {
        colors: [makeEntry(lightColor, false), makeEntry(darkColor, true)],
        info: {
          author: "xcode",
          version: 1,
        },
      },
      null,
      2,
    ) + "\n"
  );
}

function makeAssetCatalogRootJson() {
  return (
    JSON.stringify(
      {
        info: {
          author: "xcode",
          version: 1,
        },
      },
      null,
      2,
    ) + "\n"
  );
}

export function buildProductArtifacts(doc, resolved, product, version) {
  if (!SUPPORTED_PRODUCTS.includes(product)) {
    throw new Error(`Unsupported product "${product}". Expected one of: ${SUPPORTED_PRODUCTS.join(", ")}.`);
  }

  const files = new Map();
  files.set("tokens.css", generateCss(doc, resolved, product, version));
  files.set("DesignTokens.swift", generateSwift(doc, resolved, product, version));
  files.set("Colors.xcassets/Contents.json", makeAssetCatalogRootJson());

  const colors = buildProductColorTable(doc, resolved, product);
  for (const entry of colors) {
    files.set(
      `Colors.xcassets/${entry.colorSetName}.colorset/Contents.json`,
      makeColorSetJson(entry.light, entry.dark),
    );
  }
  return files;
}

function walkExistingFiles(dir, baseDir = dir) {
  if (!existsSync(dir)) return [];
  const results = [];
  for (const entry of readdirSync(dir, { withFileTypes: true })) {
    const full = join(dir, entry.name);
    if (entry.isDirectory()) {
      results.push(...walkExistingFiles(full, baseDir));
    } else if (entry.isFile()) {
      results.push(relative(baseDir, full).replaceAll("\\", "/"));
    }
  }
  return results.sort();
}

export function writeOrCheckArtifacts(fileMap, outDir, { check = false } = {}) {
  const drifts = [];

  if (check) {
    for (const [relPath, expectedContent] of fileMap.entries()) {
      const fullPath = join(outDir, relPath);
      if (!existsSync(fullPath)) {
        drifts.push(`MISSING: ${relPath}`);
        continue;
      }
      const actualContent = readFileSync(fullPath, "utf8");
      if (actualContent !== expectedContent) {
        drifts.push(`DRIFT: ${relPath}`);
      }
    }

    const xcassetsDir = join(outDir, "Colors.xcassets");
    if (existsSync(xcassetsDir)) {
      const existingAssets = walkExistingFiles(xcassetsDir, outDir);
      for (const relPath of existingAssets) {
        if (!fileMap.has(relPath)) {
          drifts.push(`STALE: ${relPath}`);
        }
      }
    }

    return { ok: drifts.length === 0, drifts, written: 0 };
  }

  mkdirSync(outDir, { recursive: true });

  // Prune stale colorsets in Colors.xcassets before writing fresh files
  const xcassetsDir = join(outDir, "Colors.xcassets");
  if (existsSync(xcassetsDir)) {
    for (const entry of readdirSync(xcassetsDir, { withFileTypes: true })) {
      if (entry.isDirectory() && entry.name.endsWith(".colorset")) {
        const expectedKey = `Colors.xcassets/${entry.name}/Contents.json`;
        if (!fileMap.has(expectedKey)) {
          rmSync(join(xcassetsDir, entry.name), { recursive: true, force: true });
        }
      }
    }
  }

  let written = 0;
  for (const [relPath, content] of fileMap.entries()) {
    const fullPath = join(outDir, relPath);
    mkdirSync(dirname(fullPath), { recursive: true });
    writeFileSync(fullPath, content, "utf8");
    written += 1;
  }

  return { ok: true, drifts: [], written };
}

function readVersion(versionPath) {
  if (!existsSync(versionPath)) return "1.0.0";
  const text = readFileSync(versionPath, "utf8").trim();
  if (!text) throw new Error(`VERSION file at "${versionPath}" is empty.`);
  return text;
}

function parseCliArgs(argv) {
  const opts = {
    tokensPath: DEFAULT_TOKENS_PATH,
    versionPath: DEFAULT_VERSION_PATH,
    product: "all",
    outDir: DEFAULT_OUT_DIR,
    check: false,
    help: false,
  };

  for (let i = 0; i < argv.length; i += 1) {
    const arg = argv[i];
    if (arg === "--help" || arg === "-h") {
      opts.help = true;
    } else if (arg === "--check") {
      opts.check = true;
    } else if (arg === "--tokens") {
      opts.tokensPath = resolve(argv[++i] ?? "");
    } else if (arg === "--version-file") {
      opts.versionPath = resolve(argv[++i] ?? "");
    } else if (arg === "--product") {
      opts.product = argv[++i] ?? "";
    } else if (arg === "--out") {
      opts.outDir = resolve(argv[++i] ?? "");
    } else {
      throw new Error(`Unknown argument: ${arg}`);
    }
  }
  return opts;
}

function printUsage() {
  console.log(
    [
      "Usage: node generate-tokens.mjs [options]",
      "",
      "Options:",
      "  --tokens <path>        Path to W3C DTCG 2025.10 tokens.json (default: ../tokens.json)",
      "  --version-file <path>  Path to VERSION file (default: ../VERSION)",
      "  --product <name>       lifelog | letterroost | ledger | all (default: all)",
      "  --out <dir>            Output directory (default: ../dist)",
      "  --check                Verify generated artifacts match tokens.json with zero drift",
      "  -h, --help             Show this help message",
    ].join("\n"),
  );
}

function main() {
  const opts = parseCliArgs(process.argv.slice(2));
  if (opts.help) {
    printUsage();
    return;
  }

  const targetProducts =
    opts.product === "all"
      ? SUPPORTED_PRODUCTS
      : SUPPORTED_PRODUCTS.includes(opts.product)
        ? [opts.product]
        : null;

  if (!targetProducts) {
    throw new Error(`Invalid --product "${opts.product}". Expected lifelog|letterroost|ledger|all.`);
  }

  const { doc, resolved } = loadAndValidateTokens(opts.tokensPath);
  const version = readVersion(opts.versionPath);

  const allDrifts = [];
  let totalFiles = 0;

  for (const product of targetProducts) {
    const productOutDir = opts.product === "all" ? join(opts.outDir, product) : opts.outDir;
    const artifacts = buildProductArtifacts(doc, resolved, product, version);
    const result = writeOrCheckArtifacts(artifacts, productOutDir, { check: opts.check });
    totalFiles += artifacts.size;
    if (!result.ok) {
      for (const drift of result.drifts) {
        allDrifts.push(`[${product}] ${drift}`);
      }
    }
  }

  if (opts.check) {
    if (allDrifts.length > 0) {
      console.error(`Design token drift detected (${allDrifts.length} issue(s)):`);
      for (const line of allDrifts) {
        console.error(`  - ${line}`);
      }
      process.exitCode = 1;
      return;
    }
    console.log(
      `Design token check passed (v${version}, products: ${targetProducts.join(", ")}, ${totalFiles} files verified, zero drift).`,
    );
    return;
  }

  console.log(
    `Generated design tokens (v${version}, products: ${targetProducts.join(", ")}, ${totalFiles} files written to ${opts.outDir}).`,
  );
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
