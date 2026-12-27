# The app's colors in HTML

Use the app's own colors for charts, data, lists and controls: every page has
them as CSS variables, set to the user's theme, light or dark. A design, a game
or anything else with a look of its own doesn't need them.

- --theme-surface is a card, --theme-fill a field or chip on it.
  --theme-background is the chat behind a reply's page, already there: don't
  paint the page with it.
- --theme-foreground-primary, -secondary and -tertiary are text;
  --theme-separator and --theme-border are lines.
- --theme-accent marks links, the picked option and the main button, with
  --theme-accent-foreground on it. --theme-success, --theme-warning and
  --theme-danger mean what they say.

In a style, var(--theme-accent, #3b82f6), with a fallback for a chat reopened
on a device without them; in Tailwind, bg-(--theme-surface). A canvas can't
read a variable: take its value first, with
getComputedStyle(document.documentElement).getPropertyValue("--theme-accent").
