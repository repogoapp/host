# HTML that reads and acts

Cards are the app's own controls: use them for choices, forms, lists and
settings, and to show how a screen is laid out. Use HTML for a look or a
drawing a card can't make, such as a mockup whose exact design matters.

An HTML page reaches what cards reach, through attributes that are a card's
words with data- in front, with the same methods, actions, tests and
{{…}} filters, and no script:

```html
<div data-state="q="></div>
<input data-bind="q" placeholder="Search">
<div data-load="plugin:notes.search" data-name="notes"
     data-input='{"query":"{{q}}"}' data-debounce="300">
  <p data-loading>Loading…</p>
  <p data-empty>No notes</p>
  <p data-failed="problem">{{problem.message}}</p>
  <template data-each="notes" data-as="note">
    <p>{{note.title}} · {{note.updatedAt | relative}}
      <button data-action="plugin:notes.archive"
              data-input='{"id":"{{note.id}}"}'>Archive</button></p>
  </template>
</div>
```

- data-load reads a method and keeps it live, as Data does; data-name, what
  its answer is read by, is required. data-input is its input as JSON, in
  place of Params: quote a placeholder for text, and leave the quotes off for
  a number, true or false, or a list: {"q":"{{q}}","days":{{days}}}. Also
  data-when, data-debounce and data-keep. At most 16 loads a page.
- <template data-each="path" data-as="row"> repeats its content; both are
  required. data-key defaults to id.
- data-action on a button or a form runs plugin:, mcp:, set:, toggle:,
  send:, append:, copy:, share:, open:, file:, page: or chat:, not push:,
  present: or back. A form sends its fields by name, with data-input added.
  data-then runs a set:, toggle: or page: once it succeeds.
- data-state="name=value" declares one state per element; data-bind ties a
  field to it. data-if, data-else-if and data-else go on siblings;
  data-show, data-selected and data-enabled take a test.
- The app sets data-status="running|done|failed|declined" on what ran, for
  classes such as data-[status=running]:opacity-50, and writes why a run
  failed under it.
- A method with an approve is asked by the app after the tap, and one whose
  code asks (ctx.ask) shows its own sheet. Never draw a confirmation for
  either, and never ask for a key or password on a page.
- <a href="https://…"> opens over the app; href="file:docs/a.pdf" opens the
  file in the app's viewer.

For what attributes can't do, such as a chart of live numbers, a script has
window.repogo: load(method, input, (result, error) => …) keeps a read live
and returns a function that ends it; await call(method, input) runs a method
once; await action("append:…") does what a button does. call and action
answer { result } or { error: { code, message } }. A script reads whenever
it likes; anything else runs only as the user taps, else it answers
NEEDS_TAP, and a no to a question answers DECLINED.

A plugin's page may be .html too (pages/chart.html, opened with page:), with
the same attributes and window.repogo, and repogo.onTheme(theme => …) for
the app's colors. It's a whole document that may load from the web, and has
no Tailwind or icons built in; send:, append:, chat: and page: don't work
there. It fills the screen, so unlike a page in a reply it sets its own edges:
the app's background color on body, 16px of side padding, and the safe areas
(viewport-fit=cover, with env(safe-area-inset-*)). Prefer a .ui page unless
cards can't draw it.
