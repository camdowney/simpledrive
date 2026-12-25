"use strict"

// ─── Backup vault ─────────────────────────────────────────────────────────────

const OPEN_COMMAND = "bash open-vault.sh"

const backupUnlocked = () => !!state.backup && BackupVault.isOpen(state.backup.root)
const isSealed = (entry) => !entry.isDir && entry.name.endsWith(".age")
const openedName = (name) => name.replace(/\.age$/, "")

// While unlocked the private key is at hand, so its own public half beats the file beside it.
const backupRecipient = (vault) =>
  (BackupVault.isOpen(vault.root) && BackupVault.recipient()) || vault.publicKey

// The backup vault that path is in, if any. Asks the server unless that folder is on screen.
const backupVaultAt = async (path) => {
  if (path === state.currentPath) return state.backup
  if (Vault.covers(path)) return null
  const data = await api("GET", `/api/files?path=${encodeURIComponent(path)}`)
  return data?.backupVault ? { root: data.backupVault, publicKey: data.publicKey } : null
}

const lockBackupVault = (message) => {
  BackupVault.lock()
  releaseBackupPreview()
  if (!state.backup) return
  if (document.getElementById("browser-view").classList.contains("hidden")) {
    replacePathHash(state.currentPath)
    showBrowser({ pushHash: false })
  }
  renderFiles()
  if (message) toast(message)
}

const toggleBrowserUnlock = async (root) => {
  const on = state.unlockOff
  try {
    await api("POST", "/api/vault/browser-unlock", { path: root, on })
    if (!on && BackupVault.isOpen(root)) lockBackupVault()
    if (!on && vaultUnlocked()) lockVault()
    noteFilesChanged()
    await navigate(state.currentPath, { pushHash: false })
  } catch (e) {
    toast(e.message, true)
  }
}

// ─── Bar ──────────────────────────────────────────────────────────────────────

const renderBackupBar = () => {
  const bar = document.getElementById("backup-bar")
  bar.classList.toggle("hidden", !state.backup)
  if (!state.backup) return
  const unlocked = backupUnlocked()
  bar.classList.toggle("vault-bar-grid", state.viewMode === "grid")
  document.getElementById("backup-state").textContent = unlocked
    ? "Unlocked"
    : state.unlockOff
      ? "Script only"
      : "Locked"
  document
    .getElementById("backup-state-icon")
    .setAttribute("href", unlocked ? "#icon-unlock" : "#icon-lock")
  const lockBtn = document.getElementById("backup-lock-btn")
  lockBtn.textContent = unlocked ? "Lock" : "Unlock"
  lockBtn.classList.toggle("hidden", state.unlockOff && !unlocked)
  // Both ask for the passcode, which is what turning browser unlock off is meant to prevent.
  for (const id of ["backup-passcode-btn", "backup-recovery-btn"])
    document.getElementById(id).classList.toggle("hidden", state.unlockOff)
  document.getElementById("backup-unlock-mode-btn").textContent =
    `Turn ${state.unlockOff ? "on" : "off"} browser unlock`

  const own = unlocked && BackupVault.recipient()
  const note = document.getElementById("backup-note")
  let problem = ""
  if (own && own !== state.backup.publicKey)
    problem =
      `backup-vault.pub ${state.backup.publicKey ? "holds a different key" : "is missing"}. ` +
      `Backups made with a different key won't open here. This vault's public key is ${own}`
  else if (!state.backup.publicKey)
    problem = "backup-vault.pub is missing or damaged. Unlock the vault to see its public key."
  note.textContent = problem
  note.classList.toggle("hidden", !problem)
  document.getElementById("backup-more-btn").classList.toggle("hidden", !!state.share)
}

const withPasscode = ({ title, note = "", okLabel, onPass }) => {
  const close = showExtraModal({
    title,
    extraHtml: `
      ${note}
      <input type="password" id="backup-pass" class="modal-text-input" placeholder="Passcode"
             autocomplete="current-password" />
      <p class="vault-error hidden" id="backup-error"></p>`,
    okLabel,
    onOk: async () => {
      const input = document.getElementById("backup-pass")
      const ok = document.getElementById("modal-ok")
      if (!input.value || ok.disabled) return
      ok.disabled = true
      ok.textContent = "Checking…"
      try {
        await onPass(input.value)
        close()
      } catch (e) {
        showBackupError(e.message)
        ok.disabled = false
        ok.textContent = okLabel
        input.select()
      }
    },
  })
  document.getElementById("backup-pass").focus()
}

const showBackupError = (msg) => {
  const err = document.getElementById("backup-error")
  if (!err) return toast(msg, true)
  err.textContent = msg
  err.classList.remove("hidden")
}

const unlockBackupVault = (then) => {
  if (state.unlockOff) return toast("Browser unlock is off for this vault", true)
  const { root } = state.backup
  withPasscode({
    title: `Unlock “${baseName(root)}”`,
    okLabel: "Unlock",
    onPass: async (passcode) => {
      await BackupVault.unlock(root, passcode)
      renderFiles()
      then?.()
    },
  })
}

// ─── Creating ─────────────────────────────────────────────────────────────────

const newPasscodeHtml = `
  <input type="password" id="backup-new" class="modal-text-input"
         placeholder="Passcode (16 characters or more)" autocomplete="new-password" />
  <input type="password" id="backup-confirm" class="modal-text-input"
         placeholder="Confirm passcode" autocomplete="new-password" />
  <button type="button" class="btn btn-secondary" id="backup-suggest">Suggest a strong passcode</button>
  <p class="vault-error hidden" id="backup-error"></p>`

const wireNewPasscode = () => {
  document.getElementById("backup-suggest").addEventListener("click", () => {
    let code
    do code = Vault.makeRecoveryCode()
    while (BackupVault.passcodeProblem(code))
    for (const id of ["backup-new", "backup-confirm"]) {
      const input = document.getElementById(id)
      input.type = "text"
      input.value = code
    }
    copyText(code)
    toast("Passcode copied. Save it in your password manager.")
  })
}

const takeNewPasscode = () => {
  const passcode = document.getElementById("backup-new").value
  const problem = BackupVault.passcodeProblem(passcode)
  if (problem) throw new Error(problem)
  if (passcode !== document.getElementById("backup-confirm").value)
    throw new Error("The two passcodes don't match.")
  return passcode
}

const VAULT_POLL_MS = 2000

const shellQuote = (s) => `'${s.replace(/'/g, `'\\''`)}'`

// The key only ever goes through pipes, and a run that failed halfway can simply be repeated.
const terminalCreateCommand = (name) => {
  const enter = name ? `mkdir -p ./${shellQuote(name)} && cd ./${shellQuote(name)} && ` : ""
  return (
    `(${enter}[ ! -e backup-vault.key.age ] && [ ! -e backup-vault.pub ] && ` +
    `k=$(age-keygen) && touch .browser-unlock-off && ` +
    `printf '%s\\n' "$k" | age -p -o backup-vault.key.age && ` +
    `printf '%s\\n' "$k" | age-keygen -y > backup-vault.pub)`
  )
}

// name is empty when the open folder itself becomes the vault.
const showTerminalCreate = (here, name) => {
  const dir = name ? joinPath(here, name) : here
  const where = here === "/" ? "your Drive folder" : `“${esc(here.slice(1))}” in your Drive folder`
  const close = showExtraModal({
    title: "Create in a terminal",
    extraHtml: `
      <p class="modal-note">
        On a synced computer, open a terminal in ${where} and run:
      </p>
      ${copyBoxHtml("terminal-cmd", terminalCreateCommand(name))}
      <p class="modal-note">
        Enter a passcode of 16 characters or more. Needs age: <code>sudo apt install age</code>
      </p>
      <p class="modal-note" id="terminal-wait">Waiting for the vault to sync…</p>`,
    okLabel: "Close",
    closeOnly: true,
    onOk: () => close(),
  })
  wireCopyBoxes()
  const waiting = document.getElementById("terminal-wait")
  const check = async () => {
    if (!waiting.isConnected) return
    try {
      const data = await api("GET", `/api/files?path=${encodeURIComponent(dir)}`)
      if (data?.backupVault === dir && data.publicKey) {
        await api("POST", "/api/vault/script", { path: dir })
        noteFilesChanged()
        if (!waiting.isConnected) return
        close()
        await navigate(dir)
        return toast("Backup vault created")
      }
    } catch {
      // Not there until the sync brings it.
    }
    setTimeout(check, VAULT_POLL_MS)
  }
  check()
}

const showBackupVaultCreate = () => {
  const here = state.currentPath
  const inFolder = here !== "/"
  const close = showExtraModal({
    title: "New backup vault",
    extraHtml: `
      <p class="modal-note">
        Files are encrypted, but <strong>names stay readable</strong> so your backup script can
        delete old ones.
      </p>
      <input id="backup-name" class="modal-text-input" placeholder="Folder name" />
      ${
        inFolder
          ? `<label class="modal-check"><input type="checkbox" id="backup-here" />
               Use the open folder, “${esc(baseName(here))}”, instead of a new one. Files already in
               it stay as they are, unencrypted.</label>`
          : ""
      }
      ${newPasscodeHtml}
      <button type="button" class="btn btn-secondary ${state.share ? "hidden" : ""}"
              id="backup-terminal">Create in a terminal instead</button>
      <p class="modal-note">
        The passcode can't be reset.
      </p>`,
    okLabel: "Create backup vault",
    onOk: async () => {
      const ok = document.getElementById("modal-ok")
      if (ok.disabled) return
      const useHere = !!document.getElementById("backup-here")?.checked
      const name = document.getElementById("backup-name").value.trim()
      let made = false
      let dir = here
      try {
        if (!useHere && (!name || name.includes("/"))) throw new Error("Enter a folder name.")
        const passcode = takeNewPasscode()
        ok.disabled = true
        ok.textContent = "Creating…"
        if (!useHere) {
          dir = joinPath(here, name)
          await api("POST", "/api/files/mkdir", { path: dir })
          made = true
        }
        const publicKey = await BackupVault.create(dir, passcode)
        noteFilesChanged()
        close()
        await navigate(dir)
        showBackupCreated(dir, publicKey, passcode)
      } catch (e) {
        // Only a folder this dialog made itself is taken away again.
        if (made) await api("POST", "/api/files/delete", { path: dir }).catch(() => {})
        showBackupError(e.message)
        ok.disabled = false
        ok.textContent = "Create backup vault"
      }
    },
  })
  wireNewPasscode()
  document.getElementById("backup-terminal").addEventListener("click", () => {
    const useHere = !!document.getElementById("backup-here")?.checked
    const name = document.getElementById("backup-name").value.trim()
    if (!useHere && (!name || name.includes("/"))) return showBackupError("Enter a folder name.")
    if (!useHere && state.allEntries.some((e) => e.name === name))
      return showBackupError("That name is already taken.")
    close()
    showTerminalCreate(here, useHere ? "" : name)
  })
  document.getElementById("backup-here")?.addEventListener("change", (e) => {
    document.getElementById("backup-name").disabled = e.target.checked
  })
  document.getElementById("backup-name").focus()
}

// ─── Keys ─────────────────────────────────────────────────────────────────────

const copyBoxHtml = (id, text) => `
  <div class="copy-box">
    <code id="${id}">${esc(text)}</code>
    <button type="button" class="btn btn-secondary" data-copy="${id}">Copy</button>
  </div>`

const wireCopyBoxes = () => {
  for (const btn of document.querySelectorAll("#modal-extra [data-copy]"))
    btn.addEventListener("click", async () => {
      const done = await copyText(document.getElementById(btn.dataset.copy).textContent)
      btn.textContent = done ? "Copied" : "Couldn't copy"
      setTimeout(() => (btn.textContent = "Copy"), 1500)
    })
}

const publicKeyHtml = (publicKey) => `
  <p class="modal-note">
    For your backup script. Safe to share: it can't open anything.
  </p>
  ${copyBoxHtml("backup-pub", publicKey)}
  <p class="modal-note">
    To add a file (.tmp hides it until it's complete):
  </p>
  ${copyBoxHtml("backup-cmd", `age -r ${publicKey} -o NAME.age.tmp NAME && mv NAME.age.tmp NAME.age`)}`

const showPublicKey = () => {
  const publicKey = backupRecipient(state.backup)
  if (!publicKey) return toast("The public key file is missing. Unlock the vault to see it.", true)
  const close = showExtraModal({
    title: "Public key",
    extraHtml: publicKeyHtml(publicKey),
    okLabel: "Done",
    closeOnly: true,
    onOk: () => close(),
  })
  wireCopyBoxes()
}

const saveTextFile = (name, text) => {
  const url = URL.createObjectURL(new Blob([text], { type: "text/plain" }))
  const a = document.createElement("a")
  a.href = url
  a.download = name
  a.click()
  setTimeout(() => URL.revokeObjectURL(url), 10000)
}

const downloadRecoveryKey = async (dir, passcode) =>
  saveTextFile(`${baseName(dir)} recovery key.txt`, await BackupVault.recoveryKey(dir, passcode))

const RECOVERY_NOTE = `
  <p class="modal-note">
    The recovery key opens this vault <strong>without the passcode</strong>. Keep it offline, not
    in your Drive.
  </p>`

const showBackupCreated = (dir, publicKey, passcode) => {
  const close = showExtraModal({
    title: "Backup vault created",
    extraHtml: `
      ${publicKeyHtml(publicKey)}
      ${RECOVERY_NOTE}
      <button type="button" class="btn btn-secondary" id="backup-recovery">
        Download recovery key
      </button>
      <p class="modal-note backup-last-note">
        Lose both the passcode and this key, and the backups can't be opened.
      </p>`,
    okLabel: "Done",
    closeOnly: true,
    okClass: "btn btn-primary",
    onOk: () => close(),
  })
  wireCopyBoxes()
  document
    .getElementById("backup-recovery")
    .addEventListener("click", () =>
      downloadRecoveryKey(dir, passcode).catch((e) => toast(e.message, true))
    )
}

const showRecoveryKey = () => {
  const { root } = state.backup
  withPasscode({
    title: "Download recovery key",
    note: RECOVERY_NOTE,
    okLabel: "Download",
    onPass: (passcode) => downloadRecoveryKey(root, passcode),
  })
}

const showChangePasscode = () => {
  const { root } = state.backup
  const close = showExtraModal({
    title: "Change passcode",
    extraHtml: `
      <p class="modal-note">
        <strong>Older copies of backup-vault.key.age still open with the old passcode.</strong>
        Delete them if someone may know it.
      </p>
      <input type="password" id="backup-pass" class="modal-text-input"
             placeholder="Current passcode" autocomplete="current-password" />
      ${newPasscodeHtml}`,
    okLabel: "Change passcode",
    onOk: async () => {
      const ok = document.getElementById("modal-ok")
      if (ok.disabled) return
      try {
        const next = takeNewPasscode()
        ok.disabled = true
        ok.textContent = "Changing…"
        await BackupVault.changePasscode(root, document.getElementById("backup-pass").value, next)
        close()
        toast("Passcode changed. Older copies of the key file still use the old one.")
      } catch (e) {
        showBackupError(e.message)
        ok.disabled = false
        ok.textContent = "Change passcode"
      }
    },
  })
  wireNewPasscode()
  document.getElementById("backup-pass").focus()
}

// ─── Script ───────────────────────────────────────────────────────────────────

const SCRIPT_STATE = {
  missing: "This vault doesn't have the script yet.",
  old: "This vault has an older copy of the script.",
  current: "This vault has the current script.",
}

const showVaultScript = async (dir) => {
  const url = `/api/vault/script?path=${encodeURIComponent(dir)}`
  let info
  try {
    info = await api("GET", url)
  } catch (e) {
    return toast(e.message, true)
  }
  if (!info) return
  const needed = info.state !== "current" || info.legacy
  const close = showExtraModal({
    title: "Open without SimpleDrive",
    extraHtml: `
      <p class="modal-note">
        In a terminal in the vault's folder, run:
      </p>
      ${copyBoxHtml("script-cmd", OPEN_COMMAND)}
      <p class="modal-note">
        ${SCRIPT_STATE[info.state]}
        ${info.legacy ? "This moves the old recover.sh to the trash." : ""}
      </p>`,
    okLabel: needed ? (info.state === "missing" ? "Add script" : "Update script") : "Done",
    closeOnly: !needed,
    onOk: async () => {
      if (!needed) return close()
      try {
        await api("POST", "/api/vault/script", { path: dir })
        // A regular vault's RECOVERY.md names the script, so the two have to change together.
        if (!state.backup) await Vault.writeDocs(dir, [Vault.DOC_FILE])
        noteFilesChanged()
        close()
        showVaultScript(dir)
      } catch (e) {
        toast(e.message, true)
      }
    },
  })
  wireCopyBoxes()
}

// ─── Adding files ─────────────────────────────────────────────────────────────

const backupProgress = (total) => {
  const panel = document.getElementById("upload-progress")
  const title = document.getElementById("upload-progress-title")
  const label = document.getElementById("progress-label")
  const bar = document.getElementById("progress-bar-fill")
  let doneBytes = 0
  panel.classList.add("active")
  bar.style.width = "0%"
  title.textContent = "Preparing…"
  label.textContent = ""
  return {
    file: (name, i, n) => {
      title.textContent = `Encrypting “${name}”`
      label.textContent = `${i + 1} / ${n}`
    },
    sent: (bytes) => {
      bar.style.width = `${Math.min(100, Math.round(((doneBytes + bytes) / (total || 1)) * 100))}%`
    },
    fileDone: (size) => (doneBytes += size),
    end: () => {
      bar.style.width = "100%"
      label.textContent = "Done"
      setTimeout(() => {
        panel.classList.remove("active")
        bar.style.width = "0"
      }, 1500)
    },
  }
}

// items: { source, name, size, lastModified, relDir }. Returns the ones that didn't make it.
const sealIntoBackup = async (items, dirNames, path, vault) => {
  const recipient = backupRecipient(vault)
  if (!recipient) {
    toast("This vault's public key file is missing, so files can't be encrypted for it.", true)
    return items
  }
  const progress = backupProgress(items.reduce((n, f) => n + f.size, 0))
  const dirs = await makeUploadDirs(
    { files: items, dirs: dirNames },
    async (at, name, unique) =>
      (await api("POST", "/api/files/mkdir", { path: joinPath(under(path, at), name), unique }))
        ?.name || name
  )
  const failed = []
  for (let i = 0; i < items.length; i++) {
    const f = items[i]
    const dest = dirs.get(f.relDir)
    progress.file(f.name, i, items.length)
    try {
      if (dest === undefined) throw new Error("its folder could not be made")
      await BackupVault.add({ ...f, recipient, dir: under(path, dest), onSent: progress.sent })
      noteFilesChanged()
    } catch (e) {
      failed.push(f)
      toast(`Failed to add “${f.name}”: ${e.message}`, true)
    }
    progress.fileDone(f.size)
    if (!f.relDir && state.currentPath === path) await navigate(path, { pushHash: false })
  }
  if (state.currentPath === path) await navigate(path, { pushHash: false })
  progress.end()
  return failed
}

const uploadToBackup = ({ files, dirs }, path, vault) =>
  sealIntoBackup(
    files.map(({ file, relDir }) => ({
      source: file,
      name: file.name,
      size: file.size,
      lastModified: file.lastModified,
      relDir,
    })),
    dirs,
    path,
    vault
  )

// Files already on the drive are read back and sealed here, since the server can't encrypt.
const importToBackup = async (entries, destDir, vault, { move }) => {
  if (state.backup) return toast("Files can't go straight from one backup vault to another", true)
  const usable = entries.filter((e) => !e.isMount && !e.isVault && !e.isBackupVault && !e.isTrash)
  if (usable.length < entries.length) toast("A bucket or a vault can't go inside a vault", true)
  if (!usable.length) return
  const plan = { files: [], dirs: [], skipped: [] }
  try {
    for (const entry of usable) {
      const at = entryPath(entry)
      if (entry.isDir) {
        plan.dirs.push(entry.name)
        await scanForVault(at, entry.name, plan)
      } else plan.files.push({ ...entry, size: entry.size || 0, path: at, relDir: "" })
    }
  } catch (e) {
    return toast(e.message, true)
  }
  const failed = await sealIntoBackup(
    plan.files.map((f) => ({
      source: f.path,
      name: f.name,
      size: f.size,
      lastModified: Date.parse(f.modified) || 0,
      relDir: f.relDir,
    })),
    plan.dirs,
    destDir,
    vault
  )
  const broken = new Set(failed.map(importRootOf))
  // Whatever the scan skipped, or left without a folder, must not go when its parent is deleted.
  for (const dir of plan.skipped) broken.add(dir.split("/")[0])
  const landed = usable.filter((e) => !broken.has(e.name))
  if (!landed.length) return
  state.selected.clear()
  const n = `${landed.length} item${landed.length === 1 ? "" : "s"}`
  if (!move) return toast(`Encrypted ${n} into the backup vault`)
  for (const entry of landed)
    await api("POST", "/api/files/delete", { path: entryPath(entry) }).catch((e) =>
      toast(`“${entry.name}” was added, but the original stayed: ${e.message}`, true)
    )
  toast(`Moved ${n} into the backup vault — the unencrypted originals are in the trash`)
  navigate(state.currentPath)
}

// ─── Opening files ────────────────────────────────────────────────────────────

const TOO_BIG =
  "This file is too large for the browser to open here. " +
  `Use SimpleDrive over HTTPS, or run ${OPEN_COMMAND} in the vault's folder.`

const saveBackupFile = async (entry) => {
  const path = entryPath(entry)
  const name = openedName(entry.name)
  try {
    if (BackupVault.canStream()) await BackupVault.save(path, name)
    else {
      const url = URL.createObjectURL(new Blob(await BackupVault.read(path)))
      const a = document.createElement("a")
      a.href = url
      a.download = name
      a.click()
      setTimeout(() => URL.revokeObjectURL(url), 60000)
    }
    return true
  } catch (e) {
    if (e.locked || e.cancelled) toast("Download stopped")
    else toast(e.tooBig ? TOO_BIG : `Could not open “${entry.name}”: ${e.message}`, true)
    return false
  }
}

const saveBackupFiles = async (entries) => {
  const plain = entries.filter((e) => !isSealed(e))
  for (const e of plain) downloadPlain(relPath(e.name), e.name)
  for (const e of entries.filter(isSealed)) await saveBackupFile(e)
}

const downloadPlain = (path, name) => {
  const a = document.createElement("a")
  a.href = `/api/files/download?path=${encodeURIComponent(path)}`
  a.download = name
  a.click()
}

const MAX_BACKUP_PREVIEW = 200 << 20
const PREVIEW_MIME = { svg: "image/svg+xml", pdf: "application/pdf", mov: "video/mp4" }

let backupPreviewUrl = null
let backupPreviewSeq = 0

const releaseBackupPreview = () => {
  backupPreviewSeq++
  if (backupPreviewUrl) URL.revokeObjectURL(backupPreviewUrl)
  backupPreviewUrl = null
}

const openBackupEntry = (entry) => {
  if (!backupUnlocked()) return unlockBackupVault(() => openBackupEntry(entry))
  const name = openedName(entry.name)
  const type = fileType(name)
  const path = relPath(entry.name)
  // The viewer is shared, so it is opened on a type it paints nothing for and filled in below.
  openPreview(path, name, "sealed")
  state.previewEntry = entry
  const dl = document.getElementById("preview-download-btn")
  dl.removeAttribute("href")
  dl.onclick = (e) => {
    e.preventDefault()
    saveBackupFile(entry)
  }
  document.getElementById("preview-share-btn").classList.add("hidden")
  fillBackupPreview(path, name, type, entry.size)
}

const fillBackupPreview = async (path, name, type, size) => {
  releaseBackupPreview()
  const seq = backupPreviewSeq
  const body = document.getElementById("preview-body")
  const say = (msg) => {
    body.innerHTML = `<div class="preview-none">${esc(msg)}</div>`
  }
  const isText = type === "text" || type === "markdown"
  const limit = isText ? MAX_EDITABLE_SIZE : MAX_BACKUP_PREVIEW
  if (type === "archive") return say("No preview for this kind of file. Use Options → Download.")
  if (type === "pdf" && !EMBEDS_PDF) return say("Use Options → Download to open this PDF.")
  if (size > limit * 1.01) return say("Too large to preview. Use Options → Download.")
  say("Decrypting…")
  try {
    const parts = await BackupVault.read(path, limit)
    if (seq !== backupPreviewSeq) return
    const kind = isText ? "text/plain" : PREVIEW_MIME[extOf(name)] || `${type}/${extOf(name)}`
    const blob = new Blob(parts, { type: kind })
    if (isText) {
      const pre = document.createElement("pre")
      pre.className = "backup-text"
      pre.textContent = await blob.text()
      if (seq === backupPreviewSeq) body.replaceChildren(pre)
      return
    }
    backupPreviewUrl = URL.createObjectURL(blob)
    const tag = { image: "img", video: "video", audio: "audio", pdf: "iframe" }[type]
    const el = document.createElement(tag)
    if (tag === "video" || tag === "audio") el.controls = true
    if (tag === "img") el.alt = name
    else el.title = name
    el.onerror = () => say("This browser can't show the file. Use Options → Download.")
    el.src = backupPreviewUrl
    body.replaceChildren(el)
    document.getElementById("preview-view").classList.toggle("has-embed", type === "pdf")
    document.getElementById("preview-view").classList.toggle("has-photo", type === "image")
  } catch (e) {
    if (seq !== backupPreviewSeq) return
    say(e.tooBig ? "Too large to preview. Use Options → Download." : `Could not open: ${e.message}`)
  }
}

const wireBackupVault = () => {
  BackupVault.setAutoLockHandler(() => lockBackupVault("Vault locked after inactivity"))
  const on = (id, fn) => document.getElementById(id).addEventListener("click", fn)
  on("backup-lock-btn", () => (backupUnlocked() ? lockBackupVault() : unlockBackupVault()))
  on("backup-key-btn", showPublicKey)
  on("backup-passcode-btn", showChangePasscode)
  on("backup-recovery-btn", showRecoveryKey)
  on("backup-unlock-mode-btn", () => toggleBrowserUnlock(state.backup.root))
  on("backup-script-btn", () => showVaultScript(state.backup.root))
  on("vault-script-btn", () => showVaultScript(state.vaultRoot))
  on("vault-unlock-off-btn", () => toggleBrowserUnlock(state.vaultRoot))
  for (const id of ["vault-more", "backup-more"]) {
    const more = document.getElementById(id)
    on(`${id}-btn`, (e) => {
      e.stopPropagation()
      closePopovers(more)
      more.classList.toggle("open")
    })
    document.addEventListener("click", () => more.classList.remove("open"))
  }
}
