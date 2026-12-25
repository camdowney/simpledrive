// Loaded by the page and by vault-worker.js; the page runs it only when a worker can't start.
const VaultStream = (() => {
  const CHUNK = 8 << 20 // matches the ordinary resumable upload
  const RETRIES = 4
  const PIECE = 1 << 20 // decrypted bytes per message; age hands them over 64 KB at a time

  const sleep = (ms) => new Promise((r) => setTimeout(r, ms))
  const downloadUrl = (path) => `/api/files/download?path=${encodeURIComponent(path)}`

  const reasonOf = async (res, fallback) => {
    if (res.status === 401) return "You have been signed out."
    const data = await res.json().catch(() => null)
    return data?.error || fallback
  }

  // Gathers a stream into exact-size blocks; the flag marks the last, which may be short or empty.
  async function* blocks(stream, size) {
    const reader = stream.getReader()
    let buf = new Uint8Array(size)
    let used = 0
    try {
      for (;;) {
        const { done, value } = await reader.read()
        if (done) break
        let rest = value
        while (rest.length) {
          if (used === size) {
            yield [buf, false]
            buf = new Uint8Array(size)
            used = 0
          }
          const n = Math.min(size - used, rest.length)
          buf.set(rest.subarray(0, n), used)
          used += n
          rest = rest.subarray(n)
        }
      }
      yield [buf.subarray(0, used), true]
    } finally {
      reader.cancel().catch(() => {})
    }
  }

  const landedSoFar = async (base) => {
    const res = await fetch(`/api/files/upload/status?${base}`)
    if (!res.ok) throw new Error(await reasonOf(res, "the server refused the upload"))
    return (await res.json()).offset
  }

  // source is a File, or the path of a file already on the drive. Resolves to the saved name.
  const seal = async ({ source, recipient, dir, name, lastModified, uploadId, onProgress }) => {
    let plain
    if (typeof source === "string") {
      const res = await fetch(downloadUrl(source), { cache: "no-store" })
      if (!res.ok) throw new Error(await reasonOf(res, "could not be read"))
      plain = res.body
    } else {
      plain = source.stream()
    }
    const enc = new age.Encrypter()
    enc.addRecipient(recipient)
    const base = `path=${encodeURIComponent(dir)}&id=${uploadId}`
    let at = 0
    for await (const [block, last] of blocks(await enc.encrypt(plain), CHUNK)) {
      const url =
        `/api/files/upload/chunk?${base}&offset=${at}&name=${encodeURIComponent(name)}` +
        `&lastModified=${lastModified || 0}${last ? "&last=1" : ""}`
      // A Blob, not the bytes: Chromium keeps every raw array it sends until the page closes.
      const body = new Blob([block])
      for (let attempt = 1; ; attempt++) {
        const res = await fetch(url, { method: "POST", body }).catch(() => null)
        if (res?.ok) {
          const data = await res.json()
          if (last) return data.saved?.[0] || name
          break
        }
        if (res && res.status !== 409 && res.status < 500)
          throw new Error(await reasonOf(res, "the server refused the upload"))
        if (attempt > RETRIES) throw new Error("the connection was lost")
        await sleep(500 * 2 ** (attempt - 1))
        // The reply may be all that was lost, so ask before sending these bytes twice.
        const have = await landedSoFar(base).catch(() => at)
        if (!last && have === at + block.length) break
        if (last && at > 0 && have === 0) return name
        if (have !== at) throw new Error("the upload lost its place")
      }
      at += block.length
      onProgress?.(at)
    }
  }

  // Decrypts path into port, one piece per "pull", so a slow disk holds the network back.
  const pipe = async ({ path, identity, port, onStart }) => {
    const res = await fetch(downloadUrl(path), { cache: "no-store" })
    if (!res.ok) throw new Error(await reasonOf(res, "could not be read"))
    const sealedSize = Number(res.headers.get("content-length"))
    const dec = new age.Decrypter()
    dec.addIdentity(identity)
    const plain = await dec.decrypt(res.body)
    let size = null
    try {
      size = sealedSize ? plain.size(sealedSize) : null
    } catch {}

    const pieces = blocks(plain, PIECE)
    await new Promise((resolve, reject) => {
      port.onmessage = async ({ data }) => {
        if (data.cancel) {
          pieces.return()
          return reject(Object.assign(new Error("cancelled"), { cancelled: true }))
        }
        try {
          const { value } = await pieces.next()
          const [bytes, last] = value
          // A short final block still sits in a full-size buffer, so it is copied out first.
          const chunk = last ? bytes.slice() : bytes
          port.postMessage({ chunk, last }, [chunk.buffer])
          if (last) resolve()
        } catch (e) {
          port.postMessage({ error: true })
          reject(e)
        }
      }
      onStart(size)
    })
  }

  return { seal, pipe }
})()
