# Neutral Design Tokens Package (W3C DTCG 2025.10)

Offline-reproducible, zero-dependency design token source of truth for cross-platform Web, iOS, and macOS applications (`lifelog`, `letterroost`, `ledger`).

## Contents

- `VERSION`: Semantic version of the neutral token package (`1.0.0`).
- `tokens.json`: Canonical W3C Design Tokens Community Group (DTCG) **2025.10** Format & Color Module token source (primitive sRGB tokens, symmetric `light`/`dark` semantic tokens, per-product brand/focus/domain tokens, `radius`, and `space`).
- `scripts/generate-tokens.mjs`: Pure Node 24 ESM generator & drift checker (`--check`) producing:
  - `tokens.css` (universal `:root` + `@media (prefers-color-scheme: dark)` + `:root[data-theme="dark"]` fallbacks + CSS Color 5 `@supports (color: light-dark(white, black))` progressive enhancement)
  - `DesignTokens.swift` (SwiftUI `AppearanceMode` + `DesignTokens` + `Domain` + `Spacing` + `Radius`, Swift 6 `Sendable` safe)
  - `Colors.xcassets/` (Apple Asset Catalog universal `Any` + `Dark` sRGB ColorSets)
- `scripts/check-wcag.mjs`: Pure Node 24 ESM WCAG 2.2 contrast gate (sRGB relative luminance with source-over alpha compositing; enforces ≥ `4.5:1` for normal text and ≥ `3.0:1` for necessary non-text UI boundaries and focus indicators).
- `scripts/design-tokens.test.mjs`: Node built-in test suite (`node --test`) verifying DTCG validation, cycle/symmetry rejection, drift detection, WCAG 2.2 math, alpha compositing, and public-repo neutrality.
- `MANIFEST.sha256`: SHA-256 digest manifest of core source files and scripts.

## Usage (Node.js >= 24, Zero External Dependencies)

```bash
# Generate outputs for all products into dist/{lifelog,letterroost,ledger}/
node scripts/generate-tokens.mjs --product all --out dist

# Generate outputs for a single product
node scripts/generate-tokens.mjs --product ledger --out dist/ledger

# Drift detection (non-zero exit if any generated artifact differs or has stale files)
node scripts/generate-tokens.mjs --product all --out dist --check

# WCAG 2.2 contrast gate (non-zero exit on any failing pair)
node scripts/check-wcag.mjs --tokens tokens.json --product all

# Run unit tests
node --test scripts/design-tokens.test.mjs
```

## WCAG 2.2 Calibration Notes (v1.0.0)

- `border.strong`: Calibrated from `#CBD2DC` / `#3D4452` (previously `1.52:1` / `1.69:1`) to `#818B9A` (Light: `3.45:1` on surface, `3.22:1` on canvas, `3.07:1` on subtle) and `#6B7483` (Dark: `3.84:1` on canvas, `3.50:1` on surface, `3.30:1` on subtle, `3.13:1` on elevated) to satisfy WCAG 2.2 SC 1.4.11 (`>= 3.0:1`) across every neutral surface.
- `border.subtle`: Explicitly designated as a decorative 1px hairline border / list divider only; never use as the sole visible boundary of an input, checkbox, or secondary button.
- `text.tertiary`: Calibrated from `#646F80` / `#8892A3` to `#606B7C` (`>= 4.81:1` on all light surfaces) and `#8B95A6` (`>= 4.89:1` on all dark surfaces) for comfortable AA headroom.
- Product domain tokens (`letterroost`): `domain.star` Light (`#B05008`, `>= 4.68:1`), `domain.starIcon` Light (`#BD7504`, `>= 3.28:1`), and `domain.archive` Dark (`#C64B0C`, white label `4.76:1`) calibrated to pass WCAG 2.2 text and non-text thresholds.
