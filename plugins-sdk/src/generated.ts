import { constants } from "node:fs";
import { open, realpath, stat } from "node:fs/promises";
import { isAbsolute, relative, sep } from "node:path";
import { z } from "zod";
import type { Bucket } from "./buckets";
import type { Collection } from "./collections";
import type { Effect } from "./define";
import { MethodError } from "./errors";
import { projectAt } from "./project";
import type { Kv } from "./kv";
import type { Stream } from "./streams";
import { callFiles } from "./uploads";

// Methods for stores named in generate, so a plugin that only declares
// data is read and changed by agents and cards with no code: `<plugin>.<name>.<method>`.

export type Generated = {
  effect: Effect;
  stream?: true;
  description: string;
  input: z.ZodType;
  /** For a stream, one item. */
  output: z.ZodType;
  approve?: string;
  /** Use raw values for writes the store parses itself. */
  run: (input: any, signal: AbortSignal, raw: any) => unknown;
};

const limit = z.number().int().positive().max(500).optional();
const ttl = z.union([z.number().positive(), z.string().regex(/^\d+(\.\d+)?[smhd]$/)]).optional();

export function collectionMethods(name: string, collection: Collection<any>, schema: z.ZodObject): Record<string, Generated> {
  const id = z.object({ id: z.string() });
  const record = schema.extend({ id: z.string(), createdAt: z.string(), updatedAt: z.string() });
  return {
    list: {
      effect: "read", description: `List ${name} records, newest first unless orderBy says`,
      input: z.object({ limit, offset: z.number().int().min(0).optional(), orderBy: z.string().optional(), order: z.enum(["asc", "desc"]).optional() }),
      output: z.array(record), run: input => collection.list(input),
    },
    get: {
      effect: "read", description: `Get one ${name} record by id, or null`, input: id, output: record.nullable(),
      run: ({ id }) => collection.get(id),
    },
    create: {
      effect: "write", description: `Create a ${name} record`, input: schema, output: record,
      run: (_, _signal, raw) => collection.create(raw),
    },
    update: {
      effect: "write", description: `Update fields on a ${name} record`, input: id.extend(schema.partial().shape), output: record,
      // Defaults for omitted fields must not overwrite existing values.
      run: ({ id, ...fields }, _, raw) =>
        collection.update(id, Object.fromEntries(Object.entries(raw).filter(([key]) => Object.hasOwn(fields, key)))),
    },
    delete: {
      effect: "destructive", description: `Delete a ${name} record by id`, input: id, output: z.null(),
      approve: "Delete this record?", run: async ({ id }) => (await collection.delete(id), null),
    },
  };
}

export function kvMethods(name: string, kv: Kv<any>, schema: z.ZodType): Record<string, Generated> {
  const key = z.string().min(1);
  const entry = z.object({ key: z.string(), value: schema, expiresAt: z.string().nullable(), createdAt: z.string(), updatedAt: z.string() });
  return {
    get: {
      effect: "read", description: `Get one ${name} entry by key, or null`, input: z.object({ key }), output: entry.nullable(),
      run: ({ key }) => kv.entry(key),
    },
    list: {
      effect: "read", description: `List ${name} entries in key order, optionally by prefix`,
      input: z.object({ prefix: z.string().optional(), limit }), output: z.array(entry),
      run: (input) => kv.list(input),
    },
    set: {
      effect: "write", description: `Set a ${name} key; ttl ("5m", "1h", "7d" or ms) makes it expire`,
      input: z.object({ key, value: schema, ttl }), output: entry,
      run: ({ key, ttl }, _, raw) => kv.set(key, raw.value, { ttl }),
    },
    delete: {
      effect: "destructive", description: `Delete a ${name} key`, input: z.object({ key }), output: z.null(),
      approve: "Delete this key?", run: async ({ key }) => (await kv.delete(key), null),
    },
  };
}

export function streamMethods(name: string, stream: Stream<any>, schema: z.ZodType): Record<string, Generated> {
  const key = z.string().min(1);
  const line = z.object({ id: z.string(), key: z.string(), offset: z.number(), at: z.string(), data: schema });
  return {
    tail: {
      effect: "read", stream: true, description: `Follow a ${name} key live: its last lines (100 unless last says), then each new one, until it ends`,
      input: z.object({ key, from: z.number().int().min(0).optional(), last: z.number().int().positive().max(500).optional() }), output: line,
      run: ({ key, from, last }, signal) => stream.follow(key, { from, last, signal }),
    },
    read: {
      effect: "read", description: `Read a ${name} key's lines from an offset`,
      input: z.object({ key, from: z.number().int().min(0).optional(), limit }), output: z.array(line),
      run: ({ key, ...options }) => stream.read(key, options),
    },
    keys: {
      effect: "read", description: `List ${name} keys, most recently written first`, input: z.object({ limit }),
      output: z.array(z.object({ key: z.string(), lines: z.number(), bytes: z.number(), endedAt: z.string().nullable(), updatedAt: z.string() })),
      run: (input) => stream.keys(input),
    },
    append: {
      effect: "write", description: `Append a line to a ${name} key`, input: z.object({ key, data: schema }), output: line,
      run: ({ key }, _, raw) => stream.append(key, raw.data),
    },
    end: {
      effect: "write", description: `End a ${name} key: followers stop and appends fail`, input: z.object({ key }), output: z.null(),
      run: async ({ key }) => (await stream.end(key), null),
    },
    delete: {
      effect: "destructive", description: `Delete a ${name} key and its lines`, input: z.object({ key }), output: z.null(),
      approve: "Delete {{key}} and its lines?", run: async ({ key }) => (await stream.delete(key), null),
    },
  };
}

/**
 * Puts the file a bucket's `put` may copy: one of the call's uploads, or a file
 * in the calling project outside its dot folders, so a call can't lift keys or
 * another project's files into a bucket cards read. Every refusal reads alike,
 * so it can't tell what exists elsewhere.
 */
export async function copyFrom<T>(from: string, root: string, put: (body: Blob) => Promise<T>): Promise<T> {
  if ((callFiles.getStore() ?? []).some((file) => file.path === from)) return put(Bun.file(from));
  const refused = () => new MethodError("FORBIDDEN", `from must be a file in the project, outside its dot folders: ${from}`);
  if (!projectAt(root) || !inside(root, from)) throw refused();
  // Copied from the handle checked, so a swap after the check copies nothing else.
  const handle = await open(from, constants.O_RDONLY | constants.O_NOFOLLOW).catch(() => { throw refused(); });
  try {
    const [real, base, opened] = await Promise.all([realpath(from), realpath(root), handle.stat()]).catch(() => { throw refused(); });
    const named = await stat(real).catch(() => { throw refused(); });
    if (!inside(base, real) || !opened.isFile() || opened.ino !== named.ino || opened.dev !== named.dev) throw refused();
    return await put(Bun.file(handle.fd));
  } finally {
    await handle.close();
  }
}

/** Whether path is under base, through no dot folder. */
function inside(base: string, path: string) {
  const rel = relative(base, path);
  return rel !== "" && !isAbsolute(rel) && !rel.split(sep).some((part) => part.startsWith("."));
}

export function bucketMethods(name: string, bucket: Bucket<any>, schema: z.ZodObject, root: () => string): Record<string, Generated> {
  const id = z.string().min(1);
  const status = z.enum(["ok", "empty", "invalid", "malformed"]);
  const file = z.object({
    id: z.string(), name: z.string(), folder: z.string(), path: z.string(), size: z.number(), type: z.string(),
    meta: schema.partial(), status, problem: z.string().nullable(), revision: z.number(),
    createdAt: z.string(), updatedAt: z.string(),
  });
  const revision = z.number().int().optional();
  return {
    list: {
      effect: "read", description: `List ${name} files, newest first, optionally in one folder or with one status`,
      input: z.object({ folder: z.string().optional(), status: status.optional(), limit }), output: z.array(file),
      run: (input) => bucket.list(input),
    },
    search: {
      effect: "read", description: `Search ${name} files by name, folder and meta`,
      input: z.object({ query: z.string(), limit }), output: z.array(file),
      run: ({ query, limit }) => bucket.search(query, { limit }),
    },
    get: {
      effect: "read", description: `Get one ${name} file by id, or null`, input: z.object({ id }), output: file.nullable(),
      run: ({ id }) => bucket.get(id),
    },
    // Bytes never ride a call: text for a small file, or a path on the environment to copy.
    put: {
      effect: "write", description: `Add a file to ${name}: its name, and text or an absolute path in the project to copy`,
      input: z.object({
        name: z.string(), folder: z.string().optional(), text: z.string().optional(),
        from: z.string().refine(isAbsolute, "from is an absolute path").optional(), meta: schema.optional(),
      }),
      output: file,
      run: async ({ name, folder, text, from }, _, { meta }) => {
        if ((text === undefined) === (from === undefined)) throw new MethodError("VALIDATION", "Send text or from, one of them.");
        if (text !== undefined) return bucket.put({ name, folder, meta, body: text });
        return copyFrom(from!, root(), (body) => bucket.put({ name, folder, meta, body }));
      },
    },
    update: {
      effect: "write", description: `Change fields of a ${name} file's meta; null removes one`,
      input: z.object({ id, meta: z.record(z.string(), z.unknown()), revision }), output: file,
      run: ({ id, meta, revision }) => bucket.update(id, meta, { revision }),
    },
    move: {
      effect: "write", description: `Rename a ${name} file or move it to another folder`,
      input: z.object({ id, name: z.string().optional(), folder: z.string().optional(), revision }), output: file,
      run: ({ id, name, folder, revision }) => bucket.move(id, { name, folder }, { revision }),
    },
    delete: {
      effect: "destructive", description: `Delete a ${name} file and its meta`, input: z.object({ id }), output: z.null(),
      approve: "Delete this file?", run: async ({ id }) => (await bucket.delete(id), null),
    },
  };
}
