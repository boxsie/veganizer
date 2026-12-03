# style guide

the landing page's look and voice. the page is `cmd/site/index.html`.

## palette (veganizer's own)
- paper `#f4ecdc` ground · wrap `#eadfc8` panels, inline code · tile `#fbf8f1` cards
- ink `#231f1a` text · ink-2 `#5c5348` quiet text · rule `#cbbd9f`
- green `#2f5d3a` / `#1f3f28` awning, buttons, links · red `#b23a2a` price tags, warnings
- block `#231f1a` on `#f4ecdc`: command blocks

## type (system stacks only, no font files)
- sign: rockwell → roboto slab → dejavu serif → georgia (headings)
- tag: arial narrow → liberation sans narrow (labels, tabs, nav)
- body: system-ui · mono: ui-monospace → sf mono → consolas → liberation mono

## jokes (headings and empty bits only)
- hero ticket: meat 0.00 kg · humans in the middle 0 · 100% plant-based
- sections are "cuts" 01–07 on hanging price tags
- four seats at the counter · prep list ("wash your hands. then this.") · unwrap it ("no giblets.")
- your own counter ("no sharing knives.") · open the shop · the cold room · something smells off
- footer: no animals were proxied · no cookies, not even vegan ones

## structure
- one `section.cut#<id>` per section: ids what, before, install, slack, run, tokens, wrong
- os tabs are radio + label + css: they work without js. js only picks the visitor's tab and labels the hero button
- slack link: static href built from `slack/manifest.yaml` (works without js); js swaps `name` and `display_name` for `veganizer-<slug>`, ≤35 chars, a-z 0-9 -
- empty name box → manifest as-is (`veganizer seat` / `@veganizer`)
- version, commit and sizes are filled in by the build (`cmd/site`), never typed into the page

## hero button
- it says "get it" → "get it for <os>" and jumps to install (`#install`) with that tab open
- it never starts a download. in install, the download leads and the one-liner is the alternative
