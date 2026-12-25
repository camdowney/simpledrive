// The passcode, private key and decrypted bytes stay in this browser and never reach the server.
const BackupVault = (() => {
  const KEY_FILE = "backup-vault.key.age"
  const PUB_FILE = "backup-vault.pub"
  const MIN_PASSCODE = 16
  const MAX_IN_MEMORY = 512 << 20 // decrypted bytes held at once when nothing can stream to disk

  let open = null // { path, identity, recipient, idleTimer }
  let onAutoLock = null
  let busy = 0
  const readers = new Set() // stops whatever is still decrypting when the vault locks

  const IDLE_MS = 15 * 60 * 1000 // same as Vault

  const bump = () => {
    if (!open) return
    clearTimeout(open.idleTimer)
    open.idleTimer = setTimeout(() => {
      if (busy) return bump()
      lock()
      onAutoLock?.()
    }, IDLE_MS)
  }

  const lock = () => {
    if (!open) return
    clearTimeout(open.idleTimer)
    open = null
    for (const stop of readers) stop()
    readers.clear()
  }

  const isOpen = (root) => !!open && open.path === root

  const api = async (path, body) => {
    const res = await fetch(path, {
      method: "POST",
      headers: { "Content-Type": "application/json" },
      body: JSON.stringify(body),
    })
    if (res.ok) return
    const data = await res.json().catch(() => null)
    throw new Error(data?.error || "The server could not save the change.")
  }

  const toBase64 = (bytes) => btoa(Array.from(bytes, (b) => String.fromCharCode(b)).join(""))

  // ── Keys ────────────────────────────────────────────────────────────────────

  // Laid out like age-keygen's own files, so age -i reads it whether encrypted or not.
  const keyFileText = (identity, recipient) =>
    `# SimpleDrive backup vault, created ${new Date().toISOString()}\n` +
    `# public key: ${recipient}\n${identity}\n`

  const readKey = async (sealed, passcode) => {
    let text
    try {
      text = await Vault.openWithPassphrase(passcode, sealed.slice(), "text")
    } catch (e) {
      if (/no identity matched/.test(e.message)) throw new Error("Wrong passcode.")
      throw new Error("The vault's key file (backup-vault.key.age) is damaged.")
    }
    const identity = text.split(/\r?\n/).find((line) => line.startsWith("AGE-SECRET-KEY-"))
    if (!identity) throw new Error("The vault's key file (backup-vault.key.age) holds no key.")
    return { identity, recipient: await age.identityToRecipient(identity) }
  }

  // The key copy travels with every backup, so it has to survive guessing on someone else's machine.
  const passcodeProblem = (passcode) => {
    if (passcode.length < MIN_PASSCODE) return `Use at least ${MIN_PASSCODE} characters.`
    if (new Set(passcode.toLowerCase()).size < 8) return "That is too repetitive to be safe."
    if (
      /0123|1234|2345|3456|4567|5678|6789|abcd|qwert|asdf|password|passcode|letmein/i.test(passcode)
    )
      return "That contains a pattern that is guessed first. Try the suggested one."
    return ""
  }

  const create = async (dir, passcode) => {
    const identity = await age.generateIdentity()
    const recipient = await age.identityToRecipient(identity)
    const key = await Vault.sealWithPassphrase(passcode, keyFileText(identity, recipient))
    await api("/api/vault/backup/create", { path: dir, publicKey: recipient, key: toBase64(key) })
    const saved = await readKey(await Vault.getBytes(dir, KEY_FILE), passcode)
    if (saved.identity !== identity) throw new Error("The vault's key did not save correctly.")
    lock()
    open = { path: dir, identity, recipient, idleTimer: null }
    bump()
    return recipient
  }

  const unlock = async (dir, passcode) => {
    const { identity, recipient } = await readKey(await Vault.getBytes(dir, KEY_FILE), passcode)
    lock()
    open = { path: dir, identity, recipient, idleTimer: null }
    bump()
    return recipient
  }

  const changePasscode = async (dir, current, next) => {
    const old = await Vault.getBytes(dir, KEY_FILE)
    const { identity, recipient } = await readKey(old, current)
    const key = await Vault.sealWithPassphrase(next, keyFileText(identity, recipient))
    // Proved before it replaces the only key file: a copy that won't open would lose every backup.
    if ((await readKey(key, next)).identity !== identity)
      throw new Error("The new key file could not be checked, so nothing was changed.")
    const body = { path: dir, key: toBase64(key), replaces: toBase64(old) }
    await api("/api/vault/backup/passcode", body)
  }

  const recoveryKey = async (dir, passcode) => {
    const { identity, recipient } = await readKey(await Vault.getBytes(dir, KEY_FILE), passcode)
    return keyFileText(identity, recipient)
  }

  // ── Files ───────────────────────────────────────────────────────────────────

  const randomId = () =>
    Array.from(crypto.getRandomValues(new Uint8Array(16)), (x) =>
      x.toString(16).padStart(2, "0")
    ).join("")

  // One worker per file: ending it is the only way to stop age partway. Falls back to the page.
  const run = (job, transfer, { onSent, onStart, stoppable }) =>
    new Promise((resolve, reject) => {
      let worker = null
      let live = false
      const settle = (fn, value) => {
        worker?.terminate()
        readers.delete(stop)
        fn(value)
      }
      const stop = () => settle(reject, Object.assign(new Error("Vault locked"), { locked: true }))
      if (stoppable) readers.add(stop)
      const inPage = () => {
        worker = null
        const work =
          job.op === "seal"
            ? VaultStream.seal({ ...job, onProgress: onSent })
            : VaultStream.pipe({ ...job, onStart })
        work.then(
          (out) => settle(resolve, out),
          (e) => settle(reject, e)
        )
      }
      try {
        worker = new Worker("/static/js/vault-worker.js")
      } catch {
        return inPage()
      }
      worker.onerror = () => (live ? settle(reject, new Error("Decryption failed.")) : inPage())
      worker.onmessage = ({ data }) => {
        if (data.ready) {
          live = true
          worker.postMessage({ ...job, id: 1 }, transfer)
        } else if (data.error)
          settle(reject, Object.assign(new Error(data.error), { cancelled: data.cancelled }))
        else if (data.sent !== undefined) onSent?.(data.sent)
        else if (data.started) onStart?.(data.size)
        else if (data.done) settle(resolve, data.out)
      }
    })

  const whileBusy = async (work) => {
    busy++
    try {
      return await work
    } finally {
      busy--
      bump()
    }
  }

  // source is a File or a drive path. Needs only the public key, so it works while locked.
  const add = ({ source, recipient, dir, name, lastModified, onSent }) =>
    whileBusy(
      run(
        { op: "seal", source, recipient, dir, name: `${name}.age`, lastModified, uploadId: randomId() },
        [],
        { onSent }
      )
    )

  const friendly = (e) => {
    if (e.locked || e.cancelled) return e
    if (/no identity matched/.test(e.message))
      return new Error("it was encrypted with a different key")
    if (/tag|header|chunk|stanza|ciphertext|invalid|unexpected|eof|end of/i.test(e.message))
      return new Error("the file is damaged")
    return e
  }

  // Runs pipe, resolving start() once the header has opened and the size is known.
  const decrypting = (path, port) => {
    let started
    const start = new Promise((resolve) => (started = resolve))
    const job = { op: "pipe", path, identity: open.identity, port }
    const done = whileBusy(run(job, [port], { onStart: started, stoppable: true })).catch((e) => {
      throw friendly(e)
    })
    return { done, start: Promise.race([start, done.then(() => null)]) }
  }

  // Whole file in memory, for previews and for browsers with no way to stream to disk.
  const read = async (path, limit = MAX_IN_MEMORY) => {
    const { port1, port2 } = new MessageChannel()
    const { done, start } = decrypting(path, port2)
    done.catch(() => {})
    const size = await start
    const tooBig = () => {
      port1.postMessage({ cancel: true })
      return Object.assign(new Error("too large"), { tooBig: true })
    }
    if (size > limit) throw tooBig()
    const parts = []
    let total = 0
    const all = new Promise((resolve, reject) => {
      port1.onmessage = ({ data }) => {
        if (data.error) return
        total += data.chunk.length
        if (total > limit) return reject(tooBig())
        parts.push(data.chunk)
        if (data.last) resolve()
        else port1.postMessage({ pull: true })
      }
      port1.postMessage({ pull: true })
    })
    await Promise.race([all, done.then(() => all)])
    return parts
  }

  const canStream = () => !!navigator.serviceWorker?.controller

  // Resolves once the last byte has been handed to the browser's own downloader.
  const save = async (path, name) => {
    const worker = navigator.serviceWorker.controller
    const { port1, port2 } = new MessageChannel()
    const { done, start } = decrypting(path, port2)
    done.catch(() => {})
    const size = await start
    const id = randomId()
    // The two port halves meet here: the worker asks on its own channel, and this relays.
    const toWorker = new MessageChannel()
    const ready = new Promise((resolve, reject) => {
      toWorker.port1.onmessage = ({ data }) => {
        if (data.ready) resolve()
        else port1.postMessage(data)
      }
      setTimeout(() => reject(new Error("the browser did not start the download")), 5000)
    })
    port1.onmessage = ({ data }) =>
      toWorker.port1.postMessage(data, data.chunk ? [data.chunk.buffer] : [])
    worker.postMessage({ type: "vault-download", id, name, size }, [toWorker.port2])
    const frame = document.createElement("iframe")
    frame.hidden = true
    // Messages keep the service worker alive; a browser may stop one that looks idle mid-download.
    const ping = setInterval(() => worker.postMessage({ type: "vault-ping" }), 10000)
    try {
      await ready
      frame.src = `/vault-download/${id}`
      document.body.appendChild(frame)
      await done
    } catch (e) {
      worker.postMessage({ type: "vault-stop", id })
      port1.postMessage({ cancel: true })
      throw e
    } finally {
      clearInterval(ping)
      setTimeout(() => frame.remove(), 60000)
    }
  }

  return {
    KEY_FILE,
    PUB_FILE,
    MAX_IN_MEMORY,
    isOpen,
    openPath: () => open && open.path,
    recipient: () => open && open.recipient,
    setAutoLockHandler: (fn) => {
      onAutoLock = fn
    },
    lock,
    create,
    unlock,
    changePasscode,
    recoveryKey,
    passcodeProblem,
    add,
    read,
    save,
    canStream,
  }
})()
