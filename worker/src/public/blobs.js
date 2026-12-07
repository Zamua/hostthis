// Stored payloads as response bodies: an object from PAYLOADS, its at-rest
// encoding checked and decoded on the way out.
import { payloads, PodError, podLinkOfKey } from "../solid/pod.js";
import { zstdDecoder } from "./zstd.js";

// The object is missing or does not decode; the message names why.
export class BlobError extends Error {}

// The object lives in its owner's pod, which refused or did not answer.
export class StorageOfflineError extends BlobError {}

// The stream's first chunk is read before returning, so a missing magic or a
// damaged frame header surfaces here, where the caller can still answer 500.
// A later decode error errors the returned stream.
async function primed(stream) {
  const reader = stream.getReader();
  let first;
  try {
    first = await reader.read();
  } catch (error) {
    throw new BlobError(error.message);
  }
  return new ReadableStream({
    async pull(controller) {
      const next = first ?? await reader.read();
      first = null;
      if (next.done) {
        controller.close();
      } else {
        controller.enqueue(next.value);
      }
    },
    cancel(reason) {
      return reader.cancel(reason);
    },
  }, { highWaterMark: 0 });
}

const hex = (bytes) => [...new Uint8Array(bytes)].map((b) => b.toString(16).padStart(2, "0")).join("");

// stream, held one chunk behind, so its last bytes leave only once the whole
// matches digest (hex SHA-256), and a body of one chunk sends nothing of a
// mismatch. A runtime that cannot hash a stream refuses the bytes.
function matching(stream, digest) {
  if (!crypto.DigestStream) {
    throw new BlobError("no DigestStream to check the bytes with");
  }
  const hasher = new crypto.DigestStream("SHA-256");
  // Rejects when a cancelled read aborts the writer; nothing awaits it then.
  hasher.digest.catch(() => {});
  const writer = hasher.getWriter();
  const reader = stream.getReader();
  let held;
  return new ReadableStream({
    async pull(controller) {
      for (let next = await reader.read(); !next.done; next = await reader.read()) {
        await writer.write(next.value);
        const ready = held;
        held = next.value;
        if (ready) {
          controller.enqueue(ready);
          return;
        }
      }
      await writer.close();
      if (hex(await hasher.digest) !== digest) {
        throw new BlobError("bytes differ from the recorded digest");
      }
      if (held) {
        controller.enqueue(held);
      }
      controller.close();
    },
    cancel(reason) {
      writer.abort(reason).catch(() => {});
      return reader.cancel(reason);
    },
  }, { highWaterMark: 0 });
}

// stream, calling onError with the error that ends it early, if one does.
export function reportingErrors(stream, onError) {
  const reader = stream.getReader();
  return new ReadableStream({
    async pull(controller) {
      let next;
      try {
        next = await reader.read();
      } catch (error) {
        onError(error);
        throw error;
      }
      if (next.done) {
        controller.close();
      } else {
        controller.enqueue(next.value);
      }
    },
    cancel(reason) {
      return reader.cancel(reason);
    },
  }, { highWaterMark: 0 });
}

// The decoded bytes an entry names: its whole object, or its pack slice. An
// owner can rewrite what their pod holds, so those are held to the digest
// recorded at upload.
export async function openPayload(env, { key, offset, length, digest }) {
  let object;
  try {
    object = await payloads.get(env, key, length > 0 ? { offset, length } : undefined);
  } catch (error) {
    if (error instanceof PodError) {
      throw new StorageOfflineError(error.message);
    }
    throw error;
  }
  if (object === null) {
    throw new BlobError(`object ${key} missing`);
  }
  const decoded = object.body.pipeThrough(zstdDecoder());
  return primed(digest && podLinkOfKey(key) ? matching(decoded, digest) : decoded);
}
