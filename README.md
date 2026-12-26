# SimpleDrive

SimpleDrive is a self-hosted personal cloud drive written in Go. It serves a
folder on your machine through a fast web UI where you can browse, edit, and share your files.
Deployment is a single binary; there is no database, Docker setup, or required runtime dependencies.

![The SimpleDrive file browser](images/overview.png)

Use SimpleDrive for sensitive data at your own risk. This is a relatively new software and may contain security flaws.

## Installation

A cheap VPS running Debian/Ubuntu is perfect for SimpleDrive. Installation should take 5-10 minutes if you're already familiar with the tools used below.

**1. Download the binary** into the directory you want to run it from (we'll assume `/opt/simpledrive`):

```sh
sudo mkdir -p /opt/simpledrive
cd /opt/simpledrive
sudo curl -Lo simpledrive https://github.com/camdowney/simpledrive/releases/latest/download/simpledrive-linux-amd64
sudo chmod +x simpledrive
```

On an ARM server (Ampere, Graviton, Raspberry Pi), swap `amd64` for `arm64`.
Check with `uname -m`: `x86_64` means amd64, `aarch64` means arm64.

To upgrade later, download the new binary over the old one and restart the
service; your config and data are untouched.

<details>
<summary>Building from source instead</summary>

Requires [Go](https://go.dev/) 1.26 or newer.

```sh
git clone https://github.com/camdowney/simpledrive.git
cd simpledrive
go build -o simpledrive .
```

</details>

**2. Run setup to create a config file:**

```sh
./simpledrive setup -username X -password Y -root-dir Z -addr 127.0.0.1:8080
```

`127.0.0.1` means only this machine can connect, so nobody can go around the HTTPS set up in
step 5. If your `config.json` says `:8080`, change it to `127.0.0.1:8080` once Caddy is running.

**3. Check that it starts:**

```sh
./simpledrive
```

Stop it with Ctrl+C; the next step takes over running it.

**4. Keep it running with systemd.** Create
`/etc/systemd/system/simpledrive.service`:

```ini
[Unit]
Description=SimpleDrive
After=network.target

[Service]
User=simpledrive
WorkingDirectory=/opt/simpledrive
ExecStart=/opt/simpledrive/simpledrive
Restart=on-failure

[Install]
WantedBy=multi-user.target
```

This assumes the binary and `config.json` sit in `/opt/simpledrive` and run as a
`simpledrive` user; point the paths at wherever you put it. Then enable and start it:

```sh
sudo systemctl enable --now simpledrive
```

**5. Put HTTPS in front of it.** [Caddy](https://caddyserver.com/) handles this
automatically with a few lines of config. Add this to your `Caddyfile` (e.g.
`/etc/caddy/Caddyfile`):

```
drive.yourdomain.com {
	reverse_proxy localhost:8080
}
```

Reload Caddy (`sudo systemctl reload caddy`) and SimpleDrive is now available at
`https://drive.yourdomain.com`.

Browsers that have opened it over HTTPS then refuse plain `http://` on that hostname for a year.

## Two-factor login (optional)

Click **Set up 2FA** at the top of the page, scan the QR code with an authenticator app or paste
in the key, and enter a code. Print the backup codes: each works once if you lose your phone. It
applies right away, to new web logins and new sync devices.

To turn it off, including when you're locked out, run `sudo ./simpledrive 2fa off` in the folder
with `config.json`. `2fa on` sets it up from there too.

## Adding ffmpeg (optional)

Optionally, install [ffmpeg](https://ffmpeg.org/) (which includes ffprobe).
SimpleDrive uses it for video thumbnails, video durations, and video and
audio editing tools. Without it, everything else works normally.

```sh
sudo apt install ffmpeg
```

## Features

### Files and folders

Browse, upload, download, rename, move, copy, delete, and create files and folders from
the web UI.

**Resumable uploads:** Files over 8 MB upload in slices in case the connection drops. Partly-sent uploads live in an `.uploads`
folder at the root of your drive.

**Trash bin:** Deleting local files move them to a `.trash` folder at the root of your drive
instead of erasing it, and offers an undo. Enable "show hidden files" to browse it.

**Storage breakdown:** The disk icon in the header breaks down the storage utilization of your drive.

![Storage usage broken down by file type](images/storage-breakdown.png)

### Rich text

Use Markdown for a docs-like rich text experience. `.md` files open in a WYSIWYG editor: headings, bold, lists, tables, and links render as you type rather than as raw syntax. Why Markdown? It's platform independent and can open in any OS's default text editor.

Other text files open in a plain text editor.

![A Markdown file open in the WYSIWYG editor](images/markdown.png)

### Photos and videos

Images and videos get thumbnails and a built-in preview, backed by an on-disk
cache. Video thumbnails require ffmpeg.

**Photo resizing:** Scale a photo to a target size and quality.

**Video resizing:** Re-encode a video to 720p, 1080p, or 1440p H.264. Runs as a background job with progress and cancellation. Requires ffmpeg.

![A folder of photos and videos in grid view](images/photo-grid.png)

![A photo open in the built-in viewer](images/photo-viewer.png)

![The photo resize dialog](images/photo-resize.png)

### Audio

**Tags (playlists):** Tags are color-coded labels on files, especially used for filtering music
and building playlists. While audio is playing, turn on autoplay or shuffle
and pick one or more tags to play through them.

**Autotag:** Adds a tag to an audio file if you listen past 15 seconds, and
removes it if you skip early, which builds a playlist as you listen. Set "untagged mix" at 0% to sift through existing tags, up to 100% to audition new audio only.

**Smart volume:** Play every track at a consistent
loudness. Disabled on iOS; requires ffmpeg.

**Audio trimming:** Cut a song down to a selected span. Requires ffmpeg.

![A music folder with colored tags beside each track](images/audio-list.png)

![The audio player with shuffle, play tags, and autotag controls](images/audio-player.png)

![The audio trim dialog with start and end handles](images/audio-trimmer.png)

### Sharing

Share links give others access to a file or folder. Links can be view-only, view and edit, or drop box mode,
and can expire on their own.

![Creating a share link for a folder](images/share-links.png)

### S3-compatible mounts

External S3-compatible buckets can be mounted alongside
local storage and appear as folders at the root of the drive.

![The connect S3 bucket dialog](images/s3-connection.png)

### Vaults

A vault is a folder whose contents are encrypted with
[age](https://age-encryption.org) before they leave your browser. The server
stores opaque blobs under random names and cannot read them, even while you have
the vault open. Enter a password to read the contents; the vault can be re-locked via the "Lock" button, by closing the browser tab, or automatically after 15 minutes of inactivity.

![A locked vault prompting for a password](images/vault.png)

**Limitations:** Vaults deliberately have no thumbnails, no search, no
share links, and no media tools.

**Recovery code:** Creating a vault shows a one-time recovery code. It is the
only way in if you forget the passphrase, and there is no reset. Make sure to save it.

**Opening a vault without SimpleDrive:** New vaults contain `open-vault.sh`. In
any copy of the vault's folder on Linux, run:

```sh
bash open-vault.sh
```

It asks for the password once and opens the files in a folder that is kept in memory.
Press Enter in the terminal, or close it, and the folder is gone. It needs only the `age`
command, and offers to install it if it is missing.

- **Adding files:** drop them into a backup vault's folder. Each one is encrypted, then moves
  to "Already in the vault (read-only)". Add files to a regular vault in SimpleDrive.
- **Files already in a vault are read-only** there. Copy one out to edit it.
- **Large vaults:** if the files don't fit in memory, it asks which ones to open, and can save
  them in your home folder instead.

Other options:

- `bash open-vault.sh --all` saves decrypted copies in your home folder instead.
- `bash open-vault.sh --recovery` uses the recovery code instead of the password.
- `bash open-vault.sh --list` only lists the files.

For a vault made before this script existed, click "Open script" in its bar to add
it. On Windows, use `recover.ps1`.

**Browser unlock:** To open a vault only with the script, click "Turn off browser unlock"
in its "More" menu (unlock a regular vault first). SimpleDrive then never asks for its
password. You can turn it back on at any time, without the password.

The vault keeps its previous list of file names as `index.previous.age`, and the
script falls back to it if `index.age` is damaged. `RECOVERY.md` in each vault
explains how to open it by hand.

### Backup vaults

A backup vault is a folder your backup script can add files to but can't open.
Create one from the "+" menu. It contains:

- `backup-vault.pub`: the public key, all your script needs to encrypt
- `backup-vault.key.age`: the private key, encrypted with your passcode
- `open-vault.sh`: opens the vault without SimpleDrive, as above
- your backups, in any subfolders, as ordinary `.age` files

```sh
age -r <public key> -o backup.tar.gz.age.tmp backup.tar.gz
mv backup.tar.gz.age.tmp backup.tar.gz.age
```

Names ending in `.tmp` are ignored, so a half-written backup is never listed.

**Names are not hidden**, so your script can delete old backups by name and date.
While the vault is locked you can still list, upload and delete files. Unlock it
to preview or download them. Decryption happens in your browser.

**Passcode:** There is no reset, so download the recovery key and keep it somewhere
safe. Changing the passcode re-encrypts only `backup-vault.key.age`; older copies
of that file still open with the old passcode.

**Creating one in a terminal:** To keep the passcode out of the browser entirely, choose
"Create in a terminal instead" and run the command it shows on a synced computer. Browser
unlock starts off for that vault.

**Large files:** Downloads are decrypted as they stream, which needs HTTPS or
`localhost`. Over plain HTTP, downloads are limited to 512 MB.

### Desktop sync

The same binary keeps a folder on your computer in two-way sync with the drive.
Edits on either side flow to the other within seconds. Deletes go to the trash
on the other side (the drive's `.trash`, or your desktop's trash), so they can
be undone.

On your Linux desktop, download the binary (as in step 1) anywhere, such as
your Downloads folder, and run it once:

```sh
chmod +x ~/Downloads/simpledrive
~/Downloads/simpledrive sync
```

It copies itself to `~/.local/bin/simpledrive`, so you can delete the download,
moves to the background, so you can close the terminal, and opens
SimpleDrive Sync in your browser. Enter the drive's address, your
login and the folder to sync, and it starts. It also adds itself to your apps
menu and, unless you untick it, starts when you log in, so you won't need the
terminal again. Opening it from the menu brings the page back. From there you
can see what's syncing, follow recent activity, pause, sync now, sign out or quit.

The page is only served on `127.0.0.1`, and only to a browser opened with the
link from the app. Your device token is saved in `~/.config/simpledrive/sync.json`,
and the log goes to `~/.local/state/simpledrive/sync.log`.

<details>
<summary>Without the browser</summary>

`simpledrive sync init -server https://drive.example.com -dir ~/Drive` signs in from
the terminal, and `simpledrive sync -once` syncs a single time and exits.
`simpledrive sync -no-browser` runs in the background without opening the page,
and `simpledrive sync -foreground` stays in the terminal and logs there.

</details>

**Conflicts:** If a file changes on both sides before they sync, both versions
are kept: the server's keeps the name, and yours is saved beside it as
`notes (conflict 2026-12-04 153000 laptop).md`. An edit always beats a delete.

**Ignoring files:** List patterns in a `.sdignore` file at the top of the synced
folder, one per line. A pattern with no slash (`node_modules`, `*.tmp`) matches
at any depth; one with a slash (`/build`) matches from the top.

**Safety:** The synced folder holds a `.sdsync-folder` marker. If it goes
missing, as when the folder is an unmounted disk, sync stops rather than reading
that as every file having been deleted. Symlinks aren't synced.

**Updates:** About once an hour, and whenever a sync fails, the desktop copy compares
itself with the server's. If they differ, it shows a notification, and **Install** on its
page downloads the server's copy, swaps it in and restarts. Nothing is installed until you
say so. This needs both machines on the same CPU type. Turn the check off with
`simpledrive sync -no-update`.

**Devices:** On the server, `simpledrive devices` lists the logged-in devices and
`simpledrive devices -revoke laptop` logs one out. A device token works only for
sync, so it can't create share links or empty the trash. Changing the password signs
every device out.

**Moving from Syncthing:** Stop Syncthing for the folder, then choose the same
local folder when setting up. The first sync compares files by content,
so files already in sync aren't transferred again. Any that differ are kept
both ways as conflict copies. Syncthing's own `.stfolder` and `.stversions` are
left out on both sides, so they can be deleted once you've switched.

## Configuration

`setup` writes all seven keys below into `config.json`. Edit it in place to change anything.

| Key             | Setup flag       | Default | Meaning                                                                                |
| --------------- | ---------------- | ------- | -------------------------------------------------------------------------------------- |
| `addr`          | `-addr`          | `:8080` | Listen address as `host:port`; the colon is required. `-addr` at startup overrides it. |
| `root_dir`      | `-root-dir`      | —       | Directory served as the drive. Required.                                               |
| `username`      | `-username`      | —       | Login username. Required.                                                              |
| `password_hash` | `-password`      | —       | bcrypt hash of the password. Required; `setup` generates it.                           |
| `session_hours` | `-session-hours` | `48`    | Hours of inactivity before sign-out. Absent from `config.json`, it is 24.              |
| `trash_days`    | `-trash-days`    | `7`     | Days a deleted file stays in `.trash`. Negative keeps it indefinitely.                 |

Browsers are signed out after 90 days, however active.

Alongside `config.json`, the server keeps `thumbcache/` (thumbnails),
`prefs.json` (UI preferences), `tags.json` (tag catalog and assignments),
`mounts.json` (S3 mount definitions, including credentials), `shares.json`
(share tokens), `trash.json` (where each trashed file came from),
`devices.json` (hashed sync device tokens), `twofactor.json` (the 2FA secret), and `synchash.json` (cached file hashes for sync). Keep `config.json` itself outside `root_dir`; anything inside it is servable, and several of these files hold secrets.

## AI Disclaimer

Large portions of SimpleDrive were developed with AI tools. If you're allergic to AI,
I 100% understand and would recommend you stay far away from this project. I hold many
reservations about it as well. That being said, SimpleDrive to me represents AI usage at its best.
I wanted solutions that didn't exist but could never find the time to
develop them from scratch. SimpleDrive is now a tool I use every single day, and the value
it's provided me is immeasurable. All I can hope is that someone else out there will find value in it too!
