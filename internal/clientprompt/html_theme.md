# The app's colors in HTML

When a page should match the app around it, use the app's own colors: every
page has them as CSS variables, set to the user's theme, light or dark. A page
with a look of its own doesn't need them.

- --theme-background is the chat behind the page, --theme-surface a card on it,
  --theme-fill a field or chip.
- --theme-foreground-primary, -secondary and -tertiary are text;
  --theme-separator and --theme-border are lines.
- --theme-accent marks links, the picked option and the main button, with
  --theme-accent-foreground on it. --theme-success, --theme-warning and
  --theme-danger mean what they say.

In a style, var(--theme-accent, #3b82f6), with a fallback for a chat reopened
on a device without them; in Tailwind, bg-(--theme-background). A canvas can't
read a variable: take its value first, with
getComputedStyle(document.documentElement).getPropertyValue("--theme-accent").
