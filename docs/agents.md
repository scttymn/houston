# Setting up an app with Houston: a guide for agents

You're an AI agent helping someone deploy their app with Houston. This page is the order of work, what to check at each step, and where to stop and hand over to the human. The [README](../README.md) has the same material as a narrative for people. To work on Houston's own code, read [AGENTS.md](../AGENTS.md).

Houston deploys apps described by a Docker Compose file with an `x-houston` block. Everything goes through one CLI, `houston`, which works locally and, with `--server`, against the person's Houston server (Mission Control).

## Ground rules
- **Stop and ask the human** at every step marked **HUMAN** below. Those need their accounts, their judgment, or a secret you shouldn't handle.
- **Never put a secret on a command line, in a file you commit, or in your output.** Secrets go to `houston secrets set NAME` on stdin. `houston secrets generate NAME` makes a random one nobody sees. If a command prints a secret (`houston webhook` shows the webhook secret until the first push), pass it straight on, and don't repeat it.
- **Don't touch DNS records** that Houston didn't create. Houston marks its own with `managed-by:houston`, and refuses the rest. If a domain has an old record, the human removes it.
- **Deploys to a live app, restores, maintenance mode and deleting a project are the human's call.** Say what you're about to do and wait for a yes. `houston restore` and `houston delete` also need `--confirm <project name>`. Never add `--delete-backups` unless the human asked for exactly that: it can't be undone.
- **Check, don't assume.** Every step below has a check. Exit codes: `0` success, `1` the work failed, `2` bad flags or a bad compose file. `--follow` commands exit `0` on GO and `1` on NO-GO. `status`, `deploys`, `domains`, `snapshots`, and `inspect` take `--json`.

## 0. Find out where things stand
```sh
houston --version           # is the CLI installed?
houston status              # logged in? which server and version? which projects exist?
ls compose.yml Dockerfile   # in the app's repo: is it set up for Houston already?
```
- **No CLI:** go to step 2.
- **"not logged in to a server":** go to step 2's login.
- **No server at all:** step 1.
- **The app is already listed in `houston status`:** skip to step 5, or step 6 to add a domain.

## 1. The server (only if there isn't one)
**HUMAN:** they need a Linux server (apt, dnf or pacman), a Cloudflare account with a domain, and somewhere for backups. On the server, as root:
```sh
curl -fsSL https://github.com/scttymn/houston/releases/latest/download/install.sh | sudo sh
```
- That installs the latest release (`sudo HOUSTON_VERSION=<tag> sh` pins one). The installer checks everything before changing anything, and ends with a URL and a setup code.
- **HUMAN: first run, in the browser:**
  1. The admin login.
  2. A Cloudflare API token (Account › Cloudflare Tunnel › Edit, and Zone › DNS › Edit on the domain).
  3. Backup storage, and a restic password shown once, which they must save.
- **Check:** `https://admin.<their domain>/up` answers 200.
- Use `https://admin.<domain>` from here on. Port 3000 stays open to the network (plain HTTP) until someone closes it. **HUMAN:** on a server with a public address, they should: Settings › Security, or `houston port close` with their OK. Mission Control restarts for a few seconds.

## 2. The CLI, and logging in
Download the CLI (`darwin` or `linux`, `arm64` or `amd64`), and check its checksum. This is the latest release. If the server is pinned to an older one, use `releases/download/<tag>/…` for both files, and match `houston status`'s version.
```sh
curl -fsSLo houston https://github.com/scttymn/houston/releases/latest/download/houston-darwin-arm64
curl -fsSL https://github.com/scttymn/houston/releases/latest/download/SHA256SUMS | grep " houston-darwin-arm64$" | shasum -a 256 -c
install -m 755 houston ~/.local/bin/houston
```
- **HUMAN:** they create an API token in Mission Control (Settings › API tokens), then run `houston login https://admin.<domain>` themselves and paste it. The input is hidden.
- In CI or an agent sandbox, `HOUSTON_SERVER` and `HOUSTON_API_TOKEN` in the environment work instead of logging in. Let the human set them.
- **Check:** `houston status` prints "Houston <version> at <domain>".

## 3. Prepare the app (in its repo)
```sh
houston init
```
`init` adds only what's missing: Dockerfile stages `dev`, `test` and `production`, a `compose.yml` with an `x-houston` block, `.dockerignore` entries, and a `.env` for local secrets. Then **edit its defaults**. Houston knows no frameworks, so this is where the app's own knowledge goes:

- **The project's name:** `compose.yml`'s top-level `name:`. `init` takes it from the folder name, so fix it. It becomes `<name>.<domain>`, and can't be `admin` or `hooks`.
- **The Dockerfile:**
  - `dev` gets the dev toolchain and a command serving the mounted code, bound to `0.0.0.0` (a server bound to 127.0.0.1 is unreachable from outside its container).
  - `test` copies the code and has what the tests need.
  - `production` is the existing final stage.
  - Keep compiled dependencies out of the mounted folder.
- **The `app` service:**
  - The port it listens on in its container, as `expose: ["<port>"]`: check the Dockerfile's `EXPOSE`, since `init` may guess wrong. No host port: `houston dev` serves the app at `http://<name>.localhost`, so projects never collide.
  - The variables: `${NAME}` when the server must have it, `${NAME:-}` when dev can do without.
  - Non-secret settings as literals (a canonical host, for example).
  - A named volume for every path holding data (databases, uploads).
- **`x-houston`:**
  - `health`: a path answering 200 with no login and no database. Add a tiny `/up` route if the app has none, and make it answer on any host, ahead of any redirect.
  - `commands.test`, `commands.console`.
  - `hooks.release`: migrations, run before traffic switches.
  - `app_port`, if production listens elsewhere than dev.
- **`.env`:** `init` creates it with **blank** values. Fill in local values: generate random ones, and don't ask the human to paste secrets into chat. `.env` is gitignored, and it's for local runs only.

Then check it the way the server will run it:
```sh
houston inspect                # what Houston reads; exit 2 names any problem in compose.yml
houston test                   # exits with the test command's code
houston exec <command>         # in the app as houston dev runs it (a one-off when it isn't running); exits with the command's code
houston dev --production       # the real production image, at http://<name>-production.localhost
curl -s -o /dev/null -w "%{http_code}\n" http://<name>-production.localhost<health path>   # must be 200
```
`houston dev` prints the address once the app passes its health path. Stop `houston dev --production` afterwards (Ctrl-C, or `docker compose -p <name>-production down`). Before committing, **read "Things that bit us"** below, and check each one.

Commit the changes on a branch, and open a PR for the human to review and merge.

## 4. Link it to the server
**HUMAN** merges the PR first, since Houston reads the repo's default branch. Then:
```sh
houston link <repo git URL> --wait
```
- `link` prints a **read-only deploy key**. **HUMAN** adds it to the repo (GitHub: Settings › Deploy keys, read-only), or you do it with their OK: `gh repo deploy-key add <file> --repo <owner/repo>`. Public repos can skip the key. `--wait` carries on once Houston can read the repo.
- **The webhook:** `houston webhook` prints the URL and a secret. Add both to the repo's webhook settings, sending push events as JSON. With the human's OK you can do it with `gh api`, passing the secret on stdin (never as an argument). GitHub's first delivery, a ping, should answer 2xx.
- **Secrets:**
  ```sh
  houston secrets list --project <name>
  houston secrets set NAME --project <name> < file    # or from a pipe; never an argument
  houston secrets generate NAME --project <name>      # passwords and keys nobody needs to see
  ```
  Required secrets without a value hold deploys (HOLD). Ask the human for values only they have (API keys for other services), and have them set those themselves.

## 5. Deploy
With the human's OK:
```sh
houston deploy --server --follow --project <name>   # exit 0 on GO, 1 on NO-GO
houston status --project <name>                     # GO, the running commit, domains, the last backup
houston logs --server --project <name>
houston exec --server --project <name> <command> [args]   # in the running app on the server; exits with the command's code
```
- `exec --server` needs only `houston login` (or `HOUSTON_SERVER` and `HOUSTON_API_TOKEN`), and works from anywhere. It runs the command without a shell, stdin or terminal, so pass the program and its arguments as they are, and nothing interactive. Mission Control never logs or keeps its output. "doesn't have exec --server yet" means the server's Houston is older: ask the **HUMAN** before `houston update`. When it prints a one-time credential (gantry's `/app task auth:setup-code`), have the **HUMAN** run it themselves, so the code never enters this chat.
- After this, every push to the deploy branch deploys by itself.
- `houston rebuild --server --follow --project <name>` deploys the head again without Docker's layer cache: for a change to the server the files don't show (an unchanged commit reuses every cached build step).
- **A deploy:** a snapshot of the running version, the image built, the release hook, then the switch, only once the new version answers its health check. So a NO-GO leaves the old version serving.
- **After a NO-GO:** `houston deploys show --project <name>` prints the steps and the log. Fix it, push, and it deploys again.
- **Check:** `https://<name>.<domain><health path>` answers 200.

## 6. A custom domain (optional)
Manage custom domains, the default subdomain, and Cloudflare auto-config with `houston domains` or on the project page under **Domains**. Changes apply live without a rebuild or deploy. If DNS, `kamal-proxy`, or maintenance route updates fail, Houston rolls back every earlier step so the running domains stay unchanged.

1. **HUMAN, before adding a domain with Cloudflare auto-config on:**
   - The domain's zone must be in the same Cloudflare account.
   - Houston's Cloudflare token needs **Zone › DNS › Edit** on that zone. A token scoped to the base domain alone can see the zone but cannot change it. The human widens it in Cloudflare, or replaces it with `houston cloudflare token` on stdin. Houston checks every active zone before replacing the old token.
   - If the domain already has records pointing elsewhere, the human deletes them when ready to switch. Houston refuses to overwrite records it did not create.
2. Add or remove domains, or change settings:
   ```sh
   houston domains --project <name>                         # list active hosts and states (--json)
   houston domains add example.com --project <name>
   houston domains add www.example.com --project <name>
   houston domains remove www.example.com --project <name>
   houston domains default-subdomain off --project <name>   # requires at least one custom domain
   houston domains cloudflare off --project <name>          # manage DNS yourself; leaves existing records untouched
   ```
   Redirecting `www` to the apex is up to the app. Turning `cloudflare` off leaves existing DNS records in Cloudflare untouched. Turning `cloudflare` back on points every active hostname in Cloudflare. `x-houston.domains` and `x-houston.default_subdomain` in `compose.yml` only seed a brand-new project on its first link or first deploy and are ignored afterward.
3. Check the result with `houston domains --project <name>` or `houston status --project <name>`. Each domain shows one of these states:
   - `DNS OK`: pointed at Houston.
   - `DNS PENDING`: the zone's nameservers are not on Cloudflare yet.
   - `WILDCARD`: served by Houston's `*.<base>` record.
   - `AFTER FIRST GO`: pointed once the first deploy is GO.
   - `MANUAL`: Cloudflare auto-config is off for this project, or Cloudflare is not connected.
   - `ZONE NOT IN CLOUDFLARE YET`: the zone is not in the Cloudflare account.
   - `NO-GO`: DNS update was refused, with a reason such as a record Houston did not create.
   - `CAN'T CHECK`: Cloudflare refused or failed, often because the token lacks access to that zone.

## 7. Moving an existing app's data in (optional)
There's no import command yet. The steps that worked, each with the human's OK:
1. `houston backup --follow`: a safety snapshot.
2. `houston maintenance on`: the app's names show a maintenance page.
3. Stop the old app. Copy its data into the Houston app's volume on the server: SQLite with `sqlite3 .backup` (never a live file copy), and uploads as they are, owned by the uid the app runs as.
4. Compare row counts and run `PRAGMA integrity_check` on both sides. Then start the app, and turn `houston maintenance off`.
5. `houston backup --follow` again, a snapshot with the real data.

## Things that bit us (check these)
- **`houston test` "passes" with no tests:** a `.dockerignore` excluding `test/` keeps the tests out of the test image. Check the test output says tests ran.
- **Flaky tests fail deploys at random,** because every deploy runs them. Run `houston test` several times, and look for tests sharing files or leaving state behind.
- **Phoenix:**
  - Behind Cloudflare, `check_origin: :conn` refuses every browser, since the app sees http on its own port. List the hosts instead: `check_origin: ["//example.com", "//<name>.<domain>"]`.
  - `SECRET_KEY_BASE` must be at least 64 bytes.
- **Rails:** `RAILS_MASTER_KEY` should be `${RAILS_MASTER_KEY:-}`, optional, because `houston test` gives required variables random values, and Rails can't decrypt with a random key. Set it on the server before the first deploy.
- **The health path must not redirect.** Put it ahead of www or HTTPS redirects, since the check hits the container directly over http.
- **Ports:** `init` may guess the wrong port: `expose` must be the one the dev server listens on.
- **Worktrees:** `houston dev` in a plain `git worktree` uses the main checkout's `.env` when the worktree has none. `--as <name>` names the instance and the worktree remembers it (`--as=` forgets). After `git worktree remove`, `houston dev prune --yes` removes the instances no checkout runs any more (containers and copied data; never main's).
- **Branch names are two levels deep** (`<branch>.<name>.localhost`). A development host check that allows only one level under `.localhost` refuses them, and `houston dev` says "answered 403 Forbidden". Rails: add `config.hosts << ".<name>.localhost"` to `config/environments/development.rb`. Vite: `server.allowedHosts: [".localhost"]`. Django: `ALLOWED_HOSTS` needs `.localhost`.
- **An app that builds absolute URLs from a configured host** (mailer links, OAuth callbacks) needs `<name>.localhost` there in development.
- **A gem that needs a system library** (like `ruby-vips`) may break CI jobs that just boot the app. `require: false` lets the framework load it lazily.

## Reference
- **Commands:** `houston --help`, and `houston <command> --help` for any command.
- **Exit codes:** `0` done, `1` failed, `2` usage or a bad compose file. `--follow`: `0` GO, `1` NO-GO.
- **Machine-readable:** `--json` on `status`, `deploys`, `deploys show`, `domains`, `snapshots`, `inspect`, and `cloudflare`.
- **Domains:** `houston domains` (`list`, `add DOMAIN`, `remove DOMAIN`, `default-subdomain on|off`, `cloudflare on|off`) manages custom domains, the default `<name>.<base>` subdomain, and Cloudflare DNS auto-config live without a deploy. Failed changes roll back automatically. Changes are refused while a deploy, restore, or deletion is in flight. Turning `cloudflare` off leaves existing DNS records untouched and marks domains `MANUAL`.
- **Cloudflare:** `houston cloudflare` (the tunnel, its routes, Houston's records), and `houston cloudflare repair` after anyone changed the tunnel or records by hand (exit 1 if something couldn't be put back).
- **Updating the server:** `houston update [vX.Y.Z]`, with the human's OK, updates the server to the latest release (or that one) and follows it to the result: exit 0 on GO, 1 if it failed (and whether it went back to the old version). It's refused while a deploy, restore or backup is running; wait and try again. Mission Control restarts on the way, so for a minute or two it doesn't answer. `houston status` says "(updating to vX.Y.Z)" meanwhile. `houston update --check` has the server ask GitHub for the latest release now (it's otherwise checked every 6 hours).
- **Deleting a project:** only with the human's yes, `houston delete --confirm <name> --follow --project <name>` removes everything Houston made for it: containers, volumes, Houston's DNS records, Kamal's files, checkouts and its settings. It keeps its backups plus a final snapshot, unless `--delete-backups`. It's refused while a deploy, restore or backup is queued or running. A NO-GO during checks or the final snapshot changed nothing. A NO-GO after that leaves the project deleting (`houston status` says so), and running the same command again finishes it. Afterwards, tell the human to remove the deploy key and the webhook on the git host.
- **Renaming a project (a copy):** a new `name:` in `compose.yml` is a new app. The push's deploy holds ("compose.yml names …"), and `houston status` shows the proposal. With the human's yes, `houston copy --confirm <old name> --follow` makes the new project with no downtime (its data copied, the shared hosts handed over). Tell the human writes to the old app after the snapshot stay there unless its maintenance page is up first. `houston copy --cancel` stops one before its handover, and `houston copy --undo --confirm <new name>` reverses one. When the human is happy, deleting the old project finishes it.
- **A repo that moved or was renamed:** `houston repo` shows a project's repo URL, and `houston repo <new url>` changes it. It's checked first: the deploy key can read it, and its compose.yml names the project.
- **Port 3000:** `houston port` says whether Mission Control's port 3000 is open to the network (`--json`); `houston port close` and `houston port open` change it, with the human's OK (Mission Control restarts for a few seconds).
- **Status words:** GO, QUEUED, IN FLIGHT, NO-GO (the previous version still serves), HOLD (something blocks the next deploy, usually a secret with no value), STANDBY (linked, never deployed).
