import { definePlugin, method, z } from "@repogo/plugins";

// __title__: what it does, in a line. Keep this file to definePlugin; put API
// clients and logic in their own files beside it (__name__.ts) and call them here.
export default definePlugin({
  title: "__title__",
  icon: { symbol: "puzzlepiece.extension.fill", android: "extension", web: "puzzle", color: "blue" },
  description: "__title__",
  methods: {
    status: method(z.object({}), async (_, ctx) => ({ ok: true, project: ctx.root }), {
      effect: "read",
      description: "Whether __title__ is working, for the project that called it",
    }),
  },
});
