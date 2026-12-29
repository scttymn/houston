<p align="center"><img src="mission_control/assets/images/patch.svg" width="280" alt="Houston Mission Control"></p>

# Houston

A small self-hosted deploy orchestrator. Each project is one Docker Compose file with an `x-houston` block. One CLI works the same on your laptop and against the server. A web admin, **Mission Control**, handles Cloudflare, secrets, deploys, backups and restores.

Houston ties proven tools together rather than reinventing them: Docker runs everything, Compose describes the app, Kamal deploys it, restic backs it up, and a Cloudflare Tunnel is how the internet reaches it. It knows no frameworks. A static site, Rails, Phoenix or anything else that builds a Docker image works the same way.

- [`docs/agents.md`](docs/agents.md): for an AI agent setting up an app with Houston (the steps, the checks, and where to stop for you). Agents working on Houston itself read [`AGENTS.md`](AGENTS.md).
- [`docs/plans/`](docs/plans): how each part was built, with what was tested and found.
- [Releases](https://github.com/scttymn/houston/releases): the CLI for macOS and Linux, and the installer. Mission Control's and the runner's images are on ghcr.io, and the installer pulls them by the digests each release lists.
- [`SECURITY.md`](SECURITY.md): how to report a vulnerability, and what Houston trusts.

## What you need

- **A Linux server that installs packages with apt, dnf or pacman:** Debian, Ubuntu and their derivatives; Fedora and the RHEL family (RHEL, Rocky, Alma, CentOS Stream); Arch and its derivatives. The installer adds what's missing (Docker, git, an SSH server) with that package manager. SELinux must be permissive for now.
- **An address your browser can reach** for first-run setup, before the Cloudflare tunnel exists: on your LAN, over a VPN, or a VPS's public IP (the setup code guards the page). After setup, everything goes through Cloudflare, and rerunning the installer closes that address.
- **A Cloudflare account with a domain** (the *base domain*). Apps are served at `<name>.<base>`, and Mission Control at `admin.<base>`.
- **Docker with Compose on your laptop.** That's all the CLI needs.
- **Somewhere for backups:** a path on the server, an NFS export, or S3, B2 or SFTP.

## 1. Install the server

```sh
curl -fsSL https://github.com/scttymn/houston/releases/latest/download/install.sh | sudo sh
```

That installs the latest release. To pin one from [Releases](https://github.com/scttymn/houston/releases), use `sudo HOUSTON_VERSION=<tag> sh`.

The installer:
- checks for apt, dnf or pacman (and stops, changing nothing, if there's none, or if SELinux is enforcing)
- installs Docker, git and an SSH server if they're missing, and starts them. Docker comes from Docker's own repository on apt and dnf, and from Arch's packages on pacman
- creates a `houston` user, and checks it can SSH to the server (Kamal deploys over SSH)
- generates Mission Control's secrets in `/opt/houston/.env`, which you must keep: losing them locks away every encrypted secret
- pulls that version's Mission Control and runner images, and installs its CLI, checked against the release's `SHA256SUMS`. It checks the version exists before changing anything
- starts everything from `/opt/houston/compose.yml`: Mission Control, a registry on `localhost:5000`, and two runners

It ends with a URL and a one-time **setup code**:

```
Houston vX.Y.Z is running.
Finish setup at  http://<server address>:3000
Setup code       XXXX-XXXX
```

**To update,** run the same command again: it installs the latest release (or the `HOUSTON_VERSION` you give). Rerunning the installer also repairs, and it keeps the secrets. It restarts the runners so they use the new CLI; a deploy in flight at that moment is abandoned (NO-GO, the old version keeps serving). `HOUSTON_RUNNERS=3` changes how many runners there are.

The flight board's header and `houston status` say which version is running. Mission Control checks GitHub for a newer release every 6 hours. When one is out, "vX.Y.Z available" appears beside the version, and `houston status` adds "(vX.Y.Z available)". Nothing updates by itself.

**Or update from anywhere:** in **Settings › Releases**, **Check for updates** asks GitHub now (`houston update --check`), and **Update to vX.Y.Z** updates (`houston update`, which follows it to the end): Mission Control runs that release's installer on the server for you. Each update is listed there, with a log page like a deploy's: its steps and its log. It waits until no deploy, restore or backup is running, and holds new ones until it's done. Mission Control restarts on the way, then the board shows the new version (or, if it failed, a red "Update to vX.Y.Z failed" beside it that leads to the log). If the new version doesn't install, the server goes back to the one it ran. The first version with the button has to be installed with the command above.

**From a checkout** (working on Houston): `sudo HOUSTON_SOURCE=/path/to/houston sh install/install.sh` builds everything there, instead of pulling a release. The flight board then says `SOURCE <commit>`. Set one of `HOUSTON_VERSION` and `HOUSTON_SOURCE`, not both.

## 2. First run (in the browser)

Open the URL. The three steps:

1. **Create the admin login** with the setup code.
2. **Connect Cloudflare:** the base domain, and an API token with **Account · Cloudflare Tunnel · Edit** and **Zone · DNS · Edit** on that domain. Houston makes a tunnel with these routes:
   - `admin.<base>` → Mission Control
   - `hooks.<base>` → Mission Control, webhook paths only
   - everything else → your apps

   For the apps' names, it makes a proxied `*.<base>` record commented `managed-by:houston`. If another server already has `*.<base>`, it leaves that alone and gives each app its own `<name>.<base>` record at its first deploy instead. Then it connects the server. It never touches a DNS record without that comment.
3. **Default backup storage:** a location, a test write, and a restic password shown **once**. Save the password before you continue: without it the backups can't be read.

Mission Control is then at `https://admin.<base>`. Cloudflare Access in front of it is optional and recommended. Keep `hooks.<base>` outside Access.

**Port 3000 stays open until you close it.** It's plain HTTP, open to your network, which is handy at home and risky on a server with a public address: Docker publishes it straight past the server's firewall. **Settings › Security** shows whether it's open, and closes or opens it (Mission Control restarts for a few seconds; so does `houston port close` or `houston port open`). Closed, it's bound to `127.0.0.1`, so Mission Control answers only at `admin.<base>` and on the server itself. Updates keep your choice. If you need Mission Control without Cloudflare while it's closed, go through SSH:

```sh
ssh -L 3000:127.0.0.1:3000 you@<server>    # then open http://localhost:3000
```

`HOUSTON_BIND=<IPv4 address>` on the installer chooses where port 3000 listens for that run, overriding the saved choice: a VPN address, for example. Give it on every run. Sign-ins end after two weeks unused, and after 30 days at most. A sign-in made on port 3000 doesn't work at `admin.<base>`, and the other way round.

## 3. Install the CLI (your laptop)

Download the latest (`darwin` or `linux`, `arm64` or `amd64`). For a pinned server, use the same release: `releases/download/<tag>/…`.

```sh
curl -fsSLo ~/.local/bin/houston https://github.com/scttymn/houston/releases/latest/download/houston-darwin-arm64
chmod +x ~/.local/bin/houston && ln -sf houston ~/.local/bin/hou
houston --version
```

From a checkout, `bin/install` builds it for this machine into `~/.local/bin` instead, and `bin/release` builds all four into `dist/`.

Then make an API token in Mission Control (**Settings › API tokens**) and log in:

```sh
houston login https://admin.<base>      # asks for the token (hidden)
```

If Cloudflare Access guards `admin.<base>`, add `--access-client-id` and `--access-client-secret` (an Access service token). For `houston console --server`, add `--ssh houston@<server address>`.

## 4. Set up a project

In the project's folder:

```sh
houston init
```

`init` adds what Houston needs and changes nothing that's already there. It asks for the project's name (the folder's, by default); `houston init --name <name>` gives it without asking, for a tool running `init`.

| File | When it's missing | When it's there |
|---|---|---|
| `Dockerfile` (the one `build:` names) | Stages `base`, `dev`, `test` and `production`, serving the folder as a static site on port 8080 | An unnamed final stage is named `production`, and a missing `production`, `dev` or `test` is added, each starting as a copy of production |
| `compose.yml` | One `app` service built from the Dockerfile, exposing the port it listens on (`expose: ["8080"]`, no host port), the folder mounted for dev, and an `x-houston` block | A missing `x-houston` block is added; an existing one gets only the required keys it lacks |
| `.dockerignore` | `.git`, `.env`, `.houston` and the build files | Whichever of `.git`, `.env` and `.houston` it doesn't already exclude |
| `.env` / `.gitignore` | One line per variable the compose file references / `/.env` | Missing lines added |

A static site deploys as `init` writes it. For anything else, **edit the defaults for your project**:

- **The `dev` and `test` stages:** your dev tools and dev dependencies, and a command that serves the code `houston dev` mounts. Keep compiled dependencies out of the mounted folder.
- **The `app` service:**
  - the port it listens on in its container (`expose`), with no host port: `houston dev` serves it by name
  - the variables the app needs (`${NAME}` when the server must have it, `${NAME:-}` when dev can do without)
  - named volumes for data
  - other services (Postgres, Redis) with their images and volumes
- **`x-houston`:**
  - `health`: a path that answers 200 without a login
  - `app_port`: the port production listens on, when it isn't the one in `expose`
  - `commands.console`, `commands.test`
  - `hooks.release` (migrations, run before traffic switches)
  - `deploy` (which branch or tag deploys), `backups`
  - Manage custom domains on the project page in Mission Control or with `houston domains`.
- **Service hostnames:** write `${DB_HOST:-db}` wherever the app names a service. Plain Compose uses `db`; on the server, Houston sets it to that service's container.
- **Resource limits:** `deploy: { resources: { limits: { cpus: "2", memory: 2g } } }` on any service (the app or a database) caps it on the server, so apps sharing a server can't starve each other. `houston dev --production` runs the app under them too. `houston dev` and `houston test` leave the app's out: there its container also compiles and runs the tests, which needs more than the built app does. A database keeps its limits everywhere. Changing a database's limits restarts its container once at the next deploy; its data is kept.
- **What each app uses:** the flight board's RESOURCES column shows each app's CPU, memory and disk right now (the app and its databases together), read from Docker every 30 seconds. They're amounts, and CPU and memory also get a small donut showing the share used when every one of the app's containers has a limit. `houston status <project>` prints the same.

Then check it the way the server will run it:

```sh
houston dev                  # the dev stage, code mounted, at http://<name>.localhost
houston test                 # commands.test in a throwaway copy
houston exec <command> [args]  # any command in the app: in its dev container, or a one-off one with the same code and data
houston dev --production     # the production image, locally, at http://<name>-production.localhost
houston init                 # again: "already set up" when nothing's missing
```

**No ports in dev.** `houston dev` runs one small proxy container, `houston-dev-proxy` (kamal-proxy, as on the server), on port 80. Each `houston dev` registers its app there by name, so any number of projects run side by side with no host ports to pick or collide.
- **Branches get their own copy.** On another branch (a git worktree, say), the app is at `http://<branch>.<name>.localhost`, as its own Compose project with its own volumes. On its first run, those start as a copy of main's data, taken with main paused for the seconds the copy lasts, so nothing a branch does touches main. `houston dev --fresh` copies main's data again. The data comes from this laptop's main instance, never from the server.
- **Plain git worktrees work.** `git worktree add ../equip-login -b feature/login`, then `houston dev` in it:
  - A worktree has no `.env` of its own (git leaves untracked files out), so it uses the main checkout's.
  - `houston dev --as login` gives it a name of your own (`login.<name>.localhost`), and the worktree remembers it. `--as=` goes back to the branch's name.
  - When you're done: `git worktree remove ../equip-login`, then `houston dev prune`. It lists the branch instances no checkout runs any more, with their data's size, and removes them when you say so (`--yes` to skip asking). It never touches main's data, and leaves branches alone.
- **A branch's name has two levels**, and some frameworks' development host checks allow only one under `.localhost` (Rails, for one). If the app refuses it, `houston dev` says so; allow `.<name>.localhost` in the app's development settings. For Rails: `config.hosts << ".<name>.localhost"`.
- `HOUSTON_DEV_PORT=8080` moves the proxy off port 80 (the app is then at `<name>.localhost:8080`), and `--ports` also publishes `compose.yml`'s `ports`, for a tool that needs one.

`docker compose up` still works on its own, since the file is plain Compose.

**What Houston requires of a project:**
- a Dockerfile with `dev`, `test` and `production` stages
- a `compose.yml` with a top-level `name` (a DNS label; not `admin` or `hooks`), exactly one service with `build:`, and an `x-houston` block with `health`
- an app that listens on one port and answers 200 on the health path

`houston inspect` shows what Houston reads from the file.

## 5. Add it to Houston

Push the project to any git host that can send a webhook, then:

```sh
houston link git@github.com:you/app.git --wait
```

`link` prints a **read-only deploy key**. Add it to the repo, and `--wait` carries on once Houston can read the repo. `link` then reads `compose.yml`, lists the secrets it needs, and saves the project. It prints the **webhook URL** (`https://hooks.<base>/<name>`) and a **secret**, which is shown until the first push arrives. Add both to the repo's webhook settings, sending push events as JSON.

The same flow is **Add project** in Mission Control.

Set the secrets. Values are write-only and never taken from the command line:

```sh
houston secrets list --project app
houston secrets set RAILS_MASTER_KEY --project app < config/master.key    # stdin, or a hidden prompt
houston secrets generate POSTGRES_PASSWORD --project app                 # a random value nobody sees
```

Then deploy:

```sh
houston deploy --server --follow --project app
```

## Day to day

- **Rebuild.** `houston rebuild --server` (or **Rebuild** beside Deploy) deploys the head again without Docker's layer cache, tests and image both. Use it after a change to the server that the files don't show, such as a VM given a new CPU type: an unchanged commit reuses every cached build step. Build caches an app mounts itself (`RUN --mount=type=cache`) are kept.
- **Push to deploy.** A push rings the webhook. Mission Control reads the repo's refs itself, and a runner fetches the commit, runs `commands.test` (step 00), then deploys. Once a project's pushes arrive, Mission Control also checks its refs every 10 minutes, so a lost webhook only delays a deploy. Traffic moves only once the new version passes its health check, so a failed deploy leaves the old version serving.
- **A deploy:**
  1. a snapshot of the running version (data and code)
  2. the image built at the commit
  3. accessories booted
  4. the release hook
  5. the switch
  6. the `post_deploy` hook
- **What's running:** `houston status`, `houston deploys --project app`, `houston logs --server`, `houston console --server`.
- **A command in the running app:** `houston exec --server <command> [args]` runs it in the app's container on the server, through Mission Control with `houston login`'s token, so from anywhere. Its stdout and stderr stream to your terminal only: Mission Control never logs or keeps them, so it's how to read a one-time code, such as gantry's `houston exec --server /app task auth:setup-code`. It exits with the command's code and takes `--project <name>` outside the project's folder. Houston's flags go before the command. It isn't interactive (no stdin, no terminal; `console --server` is), and Mission Control stops it after an hour. A server on v0.5.9 or older answers that it doesn't have it yet; `houston update` first.
- **By hand on the server:** as the `houston` user, `houston deploy` in a clean checkout.
- **Status words:** GO, QUEUED, IN FLIGHT, NO-GO (the previous version still serves), HOLD (something blocks the next deploy, such as a secret with no value), STANDBY (linked, never deployed).

## Custom domains

Every new project starts with `<name>.<base>` as its default subdomain. Manage custom domains, the default subdomain, and Cloudflare DNS auto-config on the project page under **Domains**, or with `houston domains`:

```sh
houston domains --project app
houston domains list --project app
houston domains add example.com --project app
houston domains remove example.com --project app
houston domains default-subdomain off --project app
houston domains cloudflare off --project app
```

Pass `on` or `off` to `default-subdomain` and `cloudflare`. Pass `--json` to any `houston domains` subcommand to print JSON.

Domain changes apply live without rebuilding or redeploying the app. Houston updates `kamal-proxy`, Cloudflare DNS when auto-config is on, the saved project settings, and active maintenance routes. If any step fails, Houston rolls back every earlier step so the running domains stay unchanged. Houston refuses domain changes while a deploy, restore, or deletion is in flight.

- **Default subdomain.** Turn `<name>.<base>` off once the project has at least one custom domain. You cannot remove the last custom domain while the default subdomain is off.
- **Cloudflare auto-config.** With auto-config on, Houston creates and deletes proxied CNAME records commented `managed-by:houston project:<name>`. Apex domains work through Cloudflare CNAME flattening. Turn auto-config off with `houston domains cloudflare off` or in **Domains** to manage DNS yourself. Turning auto-config off leaves existing DNS records untouched. While it is off, Houston skips DNS changes for that project during domain changes, copies, deletes, and `houston cloudflare repair`. Turning auto-config back on points every active hostname in Cloudflare.
- **Cloudflare requirements for auto-config:**
  - The domain's zone must be in the same Cloudflare account.
  - Houston's Cloudflare token needs **Zone › DNS › Edit** on that zone, not only on the base domain. A token scoped to the base domain alone can see the zone but cannot change it, so the domain shows `CAN'T CHECK`. Widen the token in Cloudflare, or replace it in **Settings › Cloudflare** or with `houston cloudflare token` from stdin. Houston checks the new token against every active zone before replacing the old one.
  - Houston never overwrites a DNS record that it did not create. Adding that domain fails with `NO-GO` until you delete the existing record in Cloudflare and try again.
- **Initial seed in `compose.yml`.** `x-houston.domains` and `x-houston.default_subdomain` only seed a brand-new project on its first link or first deploy. Later deploys ignore both keys and log a warning if either appears in `compose.yml`.

`houston domains` and `houston status --project app` show each domain's state: `DNS OK`, `DNS PENDING`, `WILDCARD`, `AFTER FIRST GO`, `MANUAL`, `ZONE NOT IN CLOUDFLARE YET`, `CAN'T CHECK`, or `NO-GO` with a reason. `MANUAL` means Cloudflare auto-config is off or Cloudflare is not connected. Redirecting `www` to the apex is up to the app.

## Backups and restore

- **Volumes and storage:**
  - Where a volume lives is chosen per project: `houston volumes place <volume> <location> --project app` (or `--local-disk`, the default) before its first deploy, or on the project page.
  - Storage locations are added in **Settings › Storage**.
  - `houston storage use <location> --project app` picks where a project backs up.
- **What's backed up:** the app's named volumes, SQLite databases found in them (copied safely while open), and every Postgres database (dumped). Other services' data isn't backed up, and the project page says so.
- **When:** daily at 03:00 (`x-houston.backups`), before every deploy, and on demand:

```sh
houston backup --follow --project app
houston snapshots --project app
houston restore <snapshot> --confirm app --follow
```

- **How many are kept:** one scheduled snapshot a day for 14 days (`backups.keep.auto`), the last 10 taken before a deploy or restore, and the last 10 you took by hand (`backups.keep.deploy` sets both). Each kind is counted by itself, so a deploy or the daily backup never pushes out one you took by hand.

- **A restore puts back code and data together, with no downtime:**
  1. the snapshot's commit and data are prepared beside the running version
  2. a safety snapshot of the running version is taken (the way back)
  3. traffic switches
  4. the old data is removed

  A failed restore leaves the running version untouched.

## Deleting a project

On the project page, **Danger zone › Delete this project** asks you to type the project's name, as GitHub does for a repo. Or:

```sh
houston delete --confirm app --follow --project app
```

- **Before anything is removed,** Houston checks Docker, Cloudflare and backup storage, then takes a final snapshot. If any of that fails, the deletion is cancelled and the app keeps serving, untouched.
- **Then everything Houston made for it goes:**
  - its containers and kamal-proxy's route
  - its volumes, and their folders on NFS or a local path
  - DNS records commented `managed-by:houston project:app` (nothing else)
  - its maintenance routes
  - its images, on the server and in Houston's registry. The registry is then garbage-collected: once no deploy is running, and holding new ones for those seconds, since a push during it could lose a layer.
  - Kamal's files for it (they hold its secret values)
  - the runners' checkouts
  - its settings, secrets and history in Mission Control
- **Backups are kept,** with the final snapshot. Add a project with the same name again, and `houston snapshots` lists them for `houston restore`. `--delete-backups` (a checkbox on the page) deletes them too, and takes no final snapshot. That can't be undone.
- **If it stops partway,** the project stays deleting and serves nothing new. Running the same command again, or pressing **Finish deleting**, finishes it.
- **Houston can't remove the deploy key and the webhook** on your git host; remove them there.

## Renaming a project: copy it

A project's name is `compose.yml`'s `name:`, so a new name is a new app. Houston copies the project to it, with no downtime, and you delete the old one when you're happy.

1. Change `name:` and push. The old project's deploy goes to HOLD ("compose.yml names …"), and its page offers **Copy to <new name>**. Nothing else happens, and the old version keeps serving.
2. Copy it, from the page or with:

   ```sh
   houston copy --confirm old-name --follow
   ```

   - **The new project** gets the old one's secrets, repo link and deploy key, webhook secret, volume placement and backup target.
   - **Its image** is built, and **its data** is copied from a snapshot of the old project taken just before it boots.
   - **Once its health check passes,** the hosts the two share move to it with no failed request (kamal-proxy's routes, and the DNS records' owner).
3. When you're happy, **Delete** the old project. Its webhook URL keeps answering for the new one, so nothing changes on the git host.
4. If the repo was renamed on the git host too, update the URL. The project copies the old one's; GitHub forwards it, but only until that name is used again. Use the **REPO** field in the project's Connect pushes panel, or:

   ```sh
   houston repo git@github.com:you/new-name.git --project new-name
   ```

   Houston checks it can read the new URL with the project's deploy key, and that its `compose.yml` names the project. Nothing else changes, and nothing redeploys.

**Writes after the snapshot:** anything written to the old app after its snapshot stays in the old app. If that matters, put its maintenance page up before copying. Houston never does it for you.

**Stopping or undoing:**
- `houston copy --cancel` (or **Cancel the copy**) stops a copy before its handover: the new project goes.
- `houston copy --undo --confirm new-name` (or **Undo the copy**) gives the hosts back to the old project with no failed request, then deletes the new one, keeping its backups.

## Cloudflare

**Settings › Cloudflare** shows the tunnel and each of its connections (the data centre, cloudflared's version, since when), the tunnel's live routes (marked DRIFT where they differ from Houston's), and Houston's DNS records in every zone, each with its project and whether it points at this server or another one. From there you can replace the API token (checked first; the old one stays if anything fails) and **Repair**, which pushes the routes and re-points Houston's own records.

```sh
houston cloudflare                 # the same view (--json)
houston cloudflare token < token   # a new API token, from stdin
houston cloudflare repair          # exit 1 if anything couldn't be put back
```

## Maintenance page

```sh
houston maintenance on --message "Back at 10:00" --project app
houston maintenance off --project app
```

The page is served by Mission Control, routed at the tunnel. It stays up whatever the app is doing, and deploys and restores never turn it off. A project can use its own page with `x-houston.maintenance: path/to/page.html`, where `{{project}}` and `{{message}}` are filled in.

## Working on Houston

The Go CLI is in `cmd/` and `internal/`; Mission Control (Go on [gantry](https://github.com/scttymn/gantry), SQLite) is in `mission_control/`. Everything builds and runs in Docker:

```sh
bin/go test ./...                    # Go tests in the toolchain container
bin/test-integration                 # the same, plus the ones that drive real Docker
houston -f mission_control/compose.yml test    # Mission Control's tests, run by Houston itself
```

**Releasing:** push a tag like `vX.Y.Z`. `.github/workflows/release.yml` runs the tests (Go, Mission Control, the installer), then publishes both images at that tag and a GitHub Release with the CLI binaries, `install.sh` and `SHA256SUMS`. Nothing is published unless the tests pass.

`install/test/install-version.sh` checks installing a release, against a fake GitHub, in a container. The other real runs are in `install/test/`. Each makes a throwaway machine and installs Houston on it:
- `install-e2e.sh ubuntu:24.04` runs the whole install, including the real Cloudflare tunnel when `.houston/cloudflare-check.env` exists.
- `deploy-e2e.sh`, `backups-e2e.sh`, `restore-e2e.sh`, `init-e2e.sh` and others cover the rest.

## License

MIT, copyright Seven Moons LLC. See [LICENSE](LICENSE).
