# bevin — Brand

A warm, calm, personal-assistant identity: **a soft, golden morning over calm,
rolling waves** — welcoming, unhurried, and yours.

## Feel
Warm · inviting · calm · friendly. Never cold/corporate, never loud.

## Logo
- **Mark** — a soft sun (radial gradient, warm center → golden edge) over a layer
  of three warm amber waves. `web/static/logo-mark.svg` (no background — for the
  header, on any surface) and `web/static/favicon.svg` (the mark in a warm
  cream rounded square — for the browser tab / app icon).
- **Wordmark** — `bevin` in **Nunito 800**, lowercase, tight tracking
  (`letter-spacing: -0.02em`), in `--text`. Rendered as HTML text next to the
  mark (not baked into the SVG), so it themes with the page.
- The mark stays legible down to ~16px (favicon). The sun is brand yellow;
  the waves are warm amber (`#DFA23A`), layered back-to-front with growing
  width, boldness, and opacity so the water reads as waves.

## Color
Soft warm yellow is the brand color. It's a *fill* color (buttons, highlights,
logo) — for yellow as *text* on light surfaces use the darker `--brand-strong`
for contrast. Neutrals are warm (cream/taupe/espresso), not cool gray.

| Token | Light | Dark | Use |
|---|---|---|---|
| `--brand` | `#F2C23C` | `#F2C23C` | hero fills (buttons, logo, highlights) |
| `--brand-hover` | `#E7B62E` | `#FFD66B` | brand fill hover |
| `--brand-strong` | `#A8791C` | `#FFD66B` | brand as **text** (AA contrast per theme) |
| `--brand-soft` | `#FBE7A8` | `#3A3320` | soft yellow surface (user bubbles, focus ring) |
| `--brand-softer` | `#FFF3D1` | `#332C1C` | very soft yellow surface |
| `--brand-contrast` | `#33291C` | `#2A220F` | text/icon on brand fills |
| `--accent` | `#D97B4E` | `#F09A6E` | secondary warm terracotta (sparing) |
| `--bg` | `#FDF8EE` | `#1D1912` | page background (warm ivory / espresso) |
| `--surface` | `#FFFFFF` | `#26211A` | cards, inputs |
| `--surface-2` | `#FBF3E2` | `#2F2920` | panels, hover, muted fills |
| `--text` | `#33291C` | `#F4EDE0` | primary text (warm espresso / cream) |
| `--text-muted` | `#8A7B64` | `#AC9F88` | secondary text |
| `--border` | `#EBDFC7` | `#3A3327` | hairlines, borders |
| `--ok` / `--warn` / `--danger` | `#6E9E52` / `#D9971F` / `#C4552E` | `#8FC46A` / `#F0B840` / `#E8703F` | status |

## Typography
- **Family:** Nunito (variable, self-hosted at `web/static/fonts/nunito-variable.woff2`,
  weights 200–1000). Rounded terminals = the warm, friendly feel. No external
  font CDN — the app is fully self-contained/offline.
- Headings `Nunito 800`, `-0.01em` tracking. Emphasis `700`, body `400/500`.
- Body line-height `1.6` for a relaxed, calm read.
- Monospace: `--font-mono` (system stack) for code.

## Theming
CSS custom properties in `web/static/brand.css`:
- `:root` = **light**; `[data-theme="dark"]` = **dark**.
- Default follows the OS (`prefers-color-scheme`); a toggle sets
  `data-theme` on `<html>` and persists `localStorage["bevin-theme"]`.
- Set the theme **before first paint** (small inline `<head>` script) to avoid
  a flash.

## Components (already styled in `brand.css`)
`.brand`, `.btn` / `.btn-primary` / `.btn-ghost`, inputs + focus ring,
`.card`, `.msg`/`.msg-user`/`.msg-assistant` (chat bubbles),
`.msg-system` (the inter-agent delivery card — panel-toned, no speech
tail, 16px mark; result accented, heartbeat the compact pill, undelivered
faded), `.chip`, `.swatch`,
`.theme-toggle`. Reference the tokens, not raw hex.

## Assets
```
web/static/logo-mark.svg      # mark (header)
web/static/favicon.svg        # mark in rounded square (tab / app icon)
web/static/brand.css          # tokens + light/dark + font + components
web/static/fonts/nunito-variable.woff2   # self-hosted font
web/static/index.html         # brand preview page (the reference)
```
All served from the embedded FS at the site root (e.g. `/brand.css`,
`/fonts/nunito-variable.woff2`, `/logo-mark.svg`).

## Email (rich HTML)

Bevin sends mail as rich HTML (the `send_agent_mail` `body_html` mode; a
plain part is hand-written or derived alongside). A mail client is not a
browser: this is the email-safe subset of the brand, with the same warmth.
The app's `brand.css` cannot be loaded — every token is inlined as a raw
value. The **light-theme** values are the email palette (mail has no dark
mode).

This is the **default** bevin brand — the fallback that keeps generated
mail polished out of the box, not a law: when the user names a style of
their own (a company or business brand doc, a saved template, "match the
look of this mail"), that style governs the design — the email-safe
constraints below stay the floor.

### Constraints (email-safe)
- **Inline `style=""` only** — no `<style>` blocks, no classes, no media
  queries, no JS. Clients strip or ignore them.
- **Table-based layout.** One outer wrapper table, `max-width: 640px`,
  centered (`margin: 0 auto`); layout tables carry
  `role="presentation"` and the legacy `border="0" cellpadding="0"
  cellspacing="0"`.
- **No external resources** — no web fonts, no remote CSS/JS/images.
  Images are `cid:` inline attachments with explicit `width`/`height`
  and `alt`. Display photos in a uniform cell and **crop to the aspect
  before attaching** — a client stretches to the attributes, it does
  not crop.
- **UTF-8, 8-bit clean.** Write the literal character — `★ – → ✓ …` —
  and use named entities only from the classic whitelist: `&amp; &lt;
  &gt; &quot; &#39; &nbsp; &hellip;`. An unknown named entity (`&starf;`
  is not an HTML entity) does not error — it prints literally, and
  that is the tell.

### Hierarchy (the standard — the content varies, the skeleton does not)

| Element | Spec |
|---|---|
| Page | body `background: #FDF8EE`; one white surface card `#FFFFFF`, `max-width: 640px`, centered, `border: 1px solid #EBDFC7`, radius 12px, padding 28–32px |
| Title | 21px, weight 800, `#33291C`, `letter-spacing: -0.01em` — one short line |
| Intro | 14px, muted `#8A7B64` — one or two sentences that frame the mail |
| Callout band | the mail's must-know (requirements, a fit bar, what to hold while scanning): `background: #FBE7A8`, `border-left: 4px solid #D97B4E`, radius 8px, padding 14px 16px; heading 14px/800, body 14px/500. **Above the options** — at most one per mail |
| Section heading | 15px/800, `#33291C`; a `#EBDFC7` hairline under it when the section is a list or table |
| Body | **14px**, 400/500, `line-height: 1.6`, `#33291C`. Body text is never smaller than table text |
| Table | 13px — dense detail sits below body size by design; header row `#FBF3E2`, weight 700; cell padding 8px 10px; `1px solid #EBDFC7` borders |
| Option row | photo 96px wide in a uniform cell (cropped to the aspect), name 13px/700, details 12px muted, price 13px/700 |
| Bottom line | the verdict at **full body size (14px)** — the last thing read is as prominent as the first; the lead word may carry `#6E9E52` (the pick) or `#D97B4E` (the caveat) |
| Footer | 12px muted under a `#EBDFC7` hairline — the mail always ends with it: `Sent by [Bevin](https://bevinai.com), an AI personal assistant, on <name>'s behalf.` — Bevin underlined, the muted color; <name> is the user's own |
| Status marks | verified `#6E9E52` · not stated / unverified `#D9971F` with the words "not stated" (never a guess) · fails `#C4552E` |

Font stack (no web fonts in mail — set once on the outer table and let
it inherit): `'Nunito', 'Segoe UI', -apple-system, 'Helvetica Neue',
Arial, sans-serif`.

The three invariants behind the sizes: **one callout, above the
options**; **body ≥ table ≥ detail**; **the verdict never shrinks under
the table it concludes**. A layout that breaks these is a redesign, not
a tweak.

### Voice
The app's voice in the mail: warm, calm, personal. State the pick, the
reason, the caveat — in that order. No sales copy, no exclamation
stack, no "Dear customer".
