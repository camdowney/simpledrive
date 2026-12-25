"use strict"

const $ = (id) => document.getElementById(id)

const post = async (path, body = {}) => {
  const res = await fetch(path, {
    method: "POST",
    headers: { "Content-Type": "application/json" },
    body: JSON.stringify(body),
  })
  const data = await res.json().catch(() => ({}))
  if (!res.ok)
    throw Object.assign(new Error(data.error || res.statusText), { needCode: data.needCode })
  return data
}

const ago = (iso) => {
  const s = Math.round((Date.now() - new Date(iso)) / 1000)
  if (s < 10) return "just now"
  if (s < 60) return `${s} s ago`
  if (s < 3600) return `${Math.round(s / 60)} min ago`
  if (s < 86400) return `${Math.round(s / 3600)} h ago`
  return new Date(iso).toLocaleDateString()
}

const bytes = (n) => {
  const units = ["B", "KB", "MB", "GB", "TB"]
  let i = 0
  while (n >= 1024 && i < units.length - 1) {
    n /= 1024
    i++
  }
  return `${n.toFixed(i && n < 10 ? 1 : 0)} ${units[i]}`
}

const home = (dir) => dir.replace(/^\/home\/[^/]+/, "~")

// Each op the engine reports, as the person on this computer would put it.
const OPS = {
  download: ["↓", "Downloaded"],
  upload: ["↑", "Uploaded"],
  "mkdir local": ["↓", "Folder added from the drive"],
  "mkdir remote": ["↑", "Folder added to the drive"],
  "delete local": ["✕", "Deleted on the drive; moved to this computer's trash"],
  "delete remote": ["✕", "Deleted here; moved to the drive's trash"],
  "move local": ["→", "Moved on the drive"],
  "move remote": ["→", "Moved here"],
  conflict: ["⚠", "Changed in both places; kept both"],
  skipped: ["–", "Not synced"],
}

const FAILED = {
  download: "Couldn't download",
  upload: "Couldn't upload",
  "delete local": "Kept here",
  "delete remote": "Kept on the drive",
  conflict: "Couldn't resolve a conflict for",
}

let status = null
let editing = false // the setup form has the person's input; polling must not overwrite it

const renderEvents = (events) => {
  const list = $("events")
  list.replaceChildren(
    ...events.map((e) => {
      const li = document.createElement("li")
      const [icon, label] = OPS[e.op] || ["•", e.op]
      const failed = e.err && e.op !== "skipped"
      if (failed) li.className = "failed"
      if (e.op === "conflict" && !e.err) li.className = "conflict"

      const iconEl = document.createElement("span")
      iconEl.className = "icon"
      iconEl.textContent = failed ? "!" : icon

      const text = document.createElement("div")
      text.className = "text"
      const p = document.createElement("div")
      p.className = "path"
      p.textContent = e.to && e.op !== "conflict" ? `${e.path} → ${e.to}` : e.path
      p.title = p.textContent
      const what = document.createElement("div")
      what.className = "what"
      if (failed) what.textContent = `${FAILED[e.op] || "Couldn't " + e.op}: ${e.err}`
      else if (e.op === "conflict")
        what.textContent = `${label}. Yours is now “${e.to.split("/").pop()}”`
      else if (e.op === "skipped") what.textContent = `${label}: ${e.err}`
      else what.textContent = label
      text.append(p, what)

      const side = document.createElement("div")
      side.className = "side"
      if (e.op === "conflict" && !e.err) {
        const show = document.createElement("button")
        show.className = "btn"
        show.textContent = "Show"
        show.onclick = () => post("/api/open", { target: "file", path: e.to })
        side.append(show)
      }
      side.append(ago(e.time))
      li.append(iconEl, text, side)
      return li
    })
  )
  $("events-empty").hidden = events.length > 0
}

const renderMain = (s) => {
  const dot = $("dot")
  dot.className = `dot ${s.state}`
  const last = s.lastSync ? `Last synced ${ago(s.lastSync)}` : ""
  const where = home(s.dir)
  let title, sub
  switch (s.state) {
    case "starting":
      title = "Checking your files…"
      sub = "The first check reads every file once, so a big folder takes a while."
      break
    case "syncing":
      title = `Syncing ${s.opsDone + 1} of ${s.opsTotal}`
      sub = where
      break
    case "paused":
      title = "Paused"
      sub = `Changes in ${where} wait until you resume.`
      break
    case "error":
      title = s.needsLogin ? "Signed out" : "Can't sync right now"
      sub = [last, where].filter(Boolean).join(" · ")
      break
    default:
      title = "Up to date"
      sub = [last, where].filter(Boolean).join(" · ")
  }
  $("title").textContent = title
  $("subtitle").textContent = sub

  const t = s.transfer
  $("progress").hidden = s.state !== "syncing"
  if (s.state === "syncing") {
    const frac = t && t.total ? t.done / t.total : 0
    const overall = (s.opsDone + frac) / s.opsTotal
    $("bar-fill").style.width = `${Math.min(100, overall * 100)}%`
    $("progress-text").textContent = t
      ? `${t.op === "upload" ? "Uploading" : "Downloading"} ${t.path} — ${bytes(t.done)} of ${bytes(t.total)}`
      : ""
  }

  const showAlert = s.state === "error" || (s.error && s.state !== "paused")
  $("alert").hidden = !showAlert
  if (showAlert) {
    let msg = s.error
    if (s.retryAt) msg += `. Trying again ${new Date(s.retryAt) > Date.now() ? "shortly" : "now"}.`
    $("alert-text").textContent = msg
  }
  $("relogin").hidden = !s.needsLogin

  $("pause").textContent = s.state === "paused" ? "Resume" : "Pause"
  $("sync-now").disabled = s.state === "paused"
  $("autostart").checked = s.autostart
  $("version").textContent = `Version ${s.version}.`
  $("update").hidden = !s.update
  if (s.update) $("update-text").textContent = `Version ${s.update.version} is ready.`
  $("install").disabled = !!s.installing
  $("install").textContent = s.installing ? "Installing…" : "Install"
  $("update-note").textContent = s.updateNote || ""
  $("update-note").hidden = !s.updateNote
  renderEvents(s.events)
}

const showSetup = (s, relogin) => {
  const form = $("setup")
  if (!editing) {
    form.device.value = s.device || s.hostname || ""
    if (relogin) {
      form.server.value = s.server
      form.dir.value = s.dir
    }
    form.autostart.checked = relogin ? s.autostart : true
  }
  $("setup-title").textContent = relogin ? "Sign in again" : "Connect to your drive"
  $("setup-lede").textContent = relogin
    ? "This computer was signed out of the drive. Sign in to pick up where it left off."
    : "Pick a folder on this computer and it stays in sync with your SimpleDrive, both ways."
  $("pick").hidden = !s.canPick
  form.hidden = false
  $("main").hidden = true
}

let reloginMode = false

const render = (s) => {
  status = s
  $("loading").hidden = true
  $("device").textContent = s.device ? `on ${s.device}` : ""
  if (s.state === "setup" || reloginMode) {
    showSetup(s, reloginMode)
    return
  }
  $("setup").hidden = true
  $("main").hidden = false
  renderMain(s)
}

const showOnly = (msg) => {
  $("loading").textContent = msg
  $("loading").hidden = false
  $("main").hidden = $("setup").hidden = true
}

const poll = async () => {
  let s
  try {
    const res = await fetch("/api/status")
    if (res.status === 401) {
      showOnly("Open SimpleDrive Sync from your apps menu to see this page.")
      return
    }
    s = await res.json()
  } catch {
    // The process is gone; a page that can't reach it says so instead of freezing.
    if ($("gone").hidden) showOnly("SimpleDrive Sync isn't running. Open it from your apps menu.")
  }
  // Kept apart from the fetch, so a page bug isn't reported as the process having stopped.
  if (s) {
    try {
      render(s)
    } catch (err) {
      showOnly(`This page hit an error: ${err.message}`)
      console.error(err)
    }
  }
  if ($("gone").hidden) setTimeout(poll, status && status.state === "syncing" ? 500 : 1500)
}

const act = (id, fn) => {
  $(id).onclick = async () => {
    const btn = $(id)
    btn.disabled = true
    try {
      await fn()
    } catch (err) {
      alert(err.message)
    } finally {
      btn.disabled = false
    }
  }
}

$("setup").addEventListener("input", () => (editing = true))

$("setup").onsubmit = async (ev) => {
  ev.preventDefault()
  const f = ev.target
  const btn = $("connect")
  btn.disabled = true
  btn.textContent = "Connecting…"
  $("setup-error").hidden = true
  try {
    await post("/api/setup", {
      server: f.server.value,
      username: f.username.value,
      password: f.password.value,
      code: f.code.value,
      device: f.device.value,
      dir: f.dir.value,
      autostart: f.autostart.checked,
    })
    f.password.value = f.code.value = ""
    $("code-field").hidden = true
    editing = reloginMode = false
  } catch (err) {
    if (err.needCode && $("code-field").hidden) {
      $("code-field").hidden = false
    } else {
      $("setup-error").textContent = err.message
      $("setup-error").hidden = false
    }
    if (err.needCode) f.code.select()
  } finally {
    btn.disabled = false
    btn.textContent = "Start syncing"
  }
}

act("pick", async () => {
  const r = await post("/api/pick")
  if (r.ok) {
    $("setup").dir.value = home(r.dir)
    editing = true
  }
})

act("sync-now", () => post("/api/sync-now"))
act("pause", () => post(status.state === "paused" ? "/api/resume" : "/api/pause"))
act("open-folder", () => post("/api/open", { target: "folder" }))
act("open-drive", () => post("/api/open", { target: "drive" }))
$("autostart").onchange = (ev) =>
  post("/api/autostart", { on: ev.target.checked }).catch((e) => alert(e.message))

$("install").onclick = () => {
  $("install").disabled = true
  post("/api/update", { hash: status.update.hash }).catch((e) => alert(e.message))
}

$("relogin").onclick = () => {
  reloginMode = true
  editing = false
  render(status)
}

act("signout", async () => {
  if (!confirm("Sign out of this computer? Your files stay in the folder but stop syncing.")) return
  await post("/api/signout")
  editing = false
})

act("quit", async () => {
  if (!confirm("Quit SimpleDrive Sync? Files stop syncing until you open it again.")) return
  await post("/api/quit")
  $("main").hidden = true
  $("gone").hidden = false
})

poll()
