import { definePlugin, method, z } from "@repogo/plugins";

// __title__: what it does, in a line. Keep this file to definePlugin; put API
// clients and logic in their own files beside it (__name__.ts) and call them here.
export default definePlugin({
  title: "__title__",
  icon: { name: "puzzle", color: "blue" },
  description: "__title__",
  methods: {
    status: method({
      description: "Whether __title__ is working, and the project it was called from",
      project: "optional",
      effect: "read",
      inputSchema: z.object({}),
      outputSchema: z.object({ ok: z.boolean(), project: z.string().nullable() }),
      execute: (_, ctx) => ({ ok: true, project: ctx.project?.path ?? null }),
    }),
  },
});
