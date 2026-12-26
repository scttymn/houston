#!/bin/sh
set -eu

HOUSTON_DIR="${HOUSTON_DIR:-/opt/houston}"
HOUSTON_SOURCE="${HOUSTON_SOURCE:-}"
HOUSTON_VERSION="${HOUSTON_VERSION:-}"
HOUSTON_REPO="${HOUSTON_REPO:-scttymn/houston}"
HOUSTON_GITHUB_API="${HOUSTON_GITHUB_API:-https://api.github.com}"
HOUSTON_GITHUB_TOKEN="${HOUSTON_GITHUB_TOKEN:-}"
HOUSTON_REGISTRY="${HOUSTON_REGISTRY:-ghcr.io}"
IMAGE="houston/mission-control:local"
CLOUDFLARED_IMAGE="cloudflare/cloudflared:2026.9.1@sha256:b269e8abd07a5bf6f3f4be65d5050b2174eca89c56a0241a8ff32a16aec454e4"
KAMAL_IMAGE="ghcr.io/basecamp/kamal:v2.12.0@sha256:7b5be276aa17bbe122887f6a1ff12865f4848111989699b9786083be95d98415"
REGISTRY_IMAGE="registry:3.1.2@sha256:c87f33837722a100572e95d7dc4bf539fc42cf68202b13c3bc03c0ff54c3a649"
RUNNER_IMAGE="houston/runner:local"
RUNNERS="${HOUSTON_RUNNERS:-2}"
HOUSTON_BIND="${HOUSTON_BIND:-}"

say() { printf '%s\n' "$*"; }
compose() { HOUSTON_BIND="${bind:-}" docker compose -f "$HOUSTON_DIR/compose.yml" "$@"; }
step() { printf '==> %s\n' "$*"; }
fail() { printf 'houston install: %s\n' "$*" >&2; exit 1; }
has() { command -v "$1" >/dev/null 2>&1; }

check_system() {
  [ "$(id -u)" = 0 ] || fail "run it as root (for example: sudo sh install.sh)"
  if has apt-get; then pm=apt
  elif has dnf; then pm=dnf
  elif has pacman; then pm=pacman
  else fail "Houston installs its prerequisites with apt, dnf or pacman; this system has none of them"
  fi
  ID="" ID_LIKE="" VERSION_CODENAME="" UBUNTU_CODENAME=""
  [ -r /etc/os-release ] && . /etc/os-release
  case "$(uname -m)" in
    x86_64) arch=amd64 ;;
    aarch64 | arm64) arch=arm64 ;;
    *) fail "unsupported architecture: $(uname -m)" ;;
  esac
  has useradd || fail "no useradd on this system; install your distro's shadow package, then run this again"
  if has getenforce && [ "$(getenforce)" = Enforcing ]; then
    fail "SELinux is enforcing, and Houston doesn't label its containers for SELinux yet: set it to permissive (setenforce 0, and SELINUX=permissive in /etc/selinux/config), then run this again"
  fi
  check_release
  check_bind
}

check_bind() {
  [ -z "$HOUSTON_BIND" ] && return 0
  printf '%s' "$HOUSTON_BIND" | grep -Eqx '([0-9]{1,3}\.){3}[0-9]{1,3}' ||
    fail "HOUSTON_BIND must be an IPv4 address, like 127.0.0.1 or 0.0.0.0 (not $HOUSTON_BIND)"
}

check_release() {
  [ -n "$HOUSTON_VERSION" ] && [ -n "$HOUSTON_SOURCE" ] && fail "set HOUSTON_VERSION or HOUSTON_SOURCE, not both"
  if [ -n "$HOUSTON_SOURCE" ]; then
    [ -f "$HOUSTON_SOURCE/mission_control/Dockerfile" ] || fail "HOUSTON_SOURCE=$HOUSTON_SOURCE has no mission_control/Dockerfile"
    return 0
  fi
  has curl || fail "installing a release needs curl"
  if [ -z "$HOUSTON_VERSION" ]; then
    latest_json=$(github "$HOUSTON_GITHUB_API/repos/$HOUSTON_REPO/releases/latest") || latest_json=""
    HOUSTON_VERSION=$(printf '%s' "$latest_json" | tr ',{}' '\n\n\n' | sed 's/^ *//; s/": *"/":"/' | sed -n 's/^"tag_name":"\([^"]*\)"$/\1/p' | head -1)
    [ -n "$HOUSTON_VERSION" ] ||
      fail "couldn't find Houston's latest release (set HOUSTON_VERSION to one, or HOUSTON_SOURCE to a checkout)"
    step "The latest release is $HOUSTON_VERSION"
  fi
  printf '%s' "$HOUSTON_VERSION" | grep -Eq '^v[0-9]+[.][0-9]+[.][0-9]+(-[0-9A-Za-z.]+)?$' ||
    fail "HOUSTON_VERSION must be a release tag like v0.1.0"
  release_json=$(github "$HOUSTON_GITHUB_API/repos/$HOUSTON_REPO/releases/tags/$HOUSTON_VERSION") ||
    fail "$HOUSTON_VERSION isn't a Houston release (or the repo is private: set HOUSTON_GITHUB_TOKEN to a token that can read it)"
  owner=${HOUSTON_REPO%%/*}
  IMAGE="$HOUSTON_REGISTRY/$owner/houston-mission-control:$HOUSTON_VERSION"
  RUNNER_IMAGE="$HOUSTON_REGISTRY/$owner/houston-runner:$HOUSTON_VERSION"
}

github() {
  if [ -n "$HOUSTON_GITHUB_TOKEN" ]; then
    printf 'header = "Authorization: Bearer %s"\n' "$HOUSTON_GITHUB_TOKEN" |
      curl -fsSL -K - -H "Accept: ${2:-application/vnd.github+json}" "$1"
  else
    curl -fsSL -H "Accept: ${2:-application/vnd.github+json}" "$1"
  fi
}

asset_url() {
  printf '%s' "$release_json" | tr ',{}' '\n\n\n' | sed 's/^ *//; s/": *"/":"/' | awk -v want="\"name\":\"$1\"" '
    /^"url":"[^"]*\/releases\/assets\/[0-9]+"$/ { u = $0; sub(/^"url":"/, "", u); sub(/"$/, "", u) }
    $0 == want && u != "" { print u; exit }'
}

fetch_asset() {
  url=$(asset_url "$1")
  [ -n "$url" ] || fail "release $HOUSTON_VERSION has no $1"
  github "$url" application/octet-stream >"$2" || fail "couldn't download $1 of $HOUSTON_VERSION"
}

release_images() {
  if [ -z "$(asset_url IMAGES)" ]; then
    step "$HOUSTON_VERSION lists no image digests; pulling by tag"
    return 0
  fi
  dir=$(mktemp -d)
  fetch_asset SHA256SUMS "$dir/SHA256SUMS"
  fetch_asset IMAGES "$dir/IMAGES"
  if ! (cd "$dir" && grep " IMAGES\$" SHA256SUMS | sha256sum -c --status); then
    rm -rf "$dir"
    fail "IMAGES doesn't match the release's SHA256SUMS; nothing was pulled"
  fi
  mc=$(sed -n 1p "$dir/IMAGES")
  runner=$(sed -n 2p "$dir/IMAGES")
  rm -rf "$dir"
  by_digest "$mc" "$IMAGE"
  by_digest "$runner" "$RUNNER_IMAGE"
  IMAGE=$mc RUNNER_IMAGE=$runner
}

by_digest() {
  printf '%s' "$1" | grep -Eqx "$(printf '%s' "$2" | sed 's/[.]/[.]/g')@sha256:[0-9a-f]{64}" ||
    fail "IMAGES names $1, not $2 by digest; nothing was pulled"
}

installed_version() { if [ -n "$HOUSTON_VERSION" ]; then printf '%s' "$HOUSTON_VERSION"; else printf 'source %.7s' "$(source_sha)"; fi; }

source_sha() { git -C "$HOUSTON_SOURCE" rev-parse HEAD 2>/dev/null || echo unknown; }

pm_install() {
  case "$pm" in
    apt) set -- env DEBIAN_FRONTEND=noninteractive apt-get install -y -qq "$@" ;;
    dnf) set -- dnf install -y -q "$@" ;;
    pacman) set -- pacman -Syu --noconfirm --needed "$@" ;;
  esac
  "$@" >/dev/null || fail "this failed: $*; run it by hand to see why, then run this again"
}

install_docker_packages() {
  case "$pm" in
    apt)
      distro=$ID codename=$VERSION_CODENAME
      case "$ID" in debian | ubuntu) ;; *)
        case " $ID_LIKE " in
          *" ubuntu "*) distro=ubuntu codename=${UBUNTU_CODENAME:-$VERSION_CODENAME} ;;
          *" debian "*) distro=debian codename=${DEBIAN_CODENAME:-$VERSION_CODENAME} ;;
          *) codename="" ;;
        esac ;;
      esac
      apt-get update -qq
      pm_install ca-certificates curl
      if [ -z "$codename" ] || ! curl -fsI "https://download.docker.com/linux/$distro/dists/$codename/Release" >/dev/null; then
        fail "Docker doesn't publish packages for ${PRETTY_NAME:-this system} (${distro:-?} ${codename:-?}): install Docker with Compose yourself, then run this again"
      fi
      install -m 0755 -d /etc/apt/keyrings
      curl -fsSL "https://download.docker.com/linux/$distro/gpg" -o /etc/apt/keyrings/docker.asc
      chmod a+r /etc/apt/keyrings/docker.asc
      printf 'deb [arch=%s signed-by=/etc/apt/keyrings/docker.asc] https://download.docker.com/linux/%s %s stable\n' \
        "$(dpkg --print-architecture)" "$distro" "$codename" >/etc/apt/sources.list.d/docker.list
      if ! apt-get update -qq || ! (pm_install docker-ce docker-ce-cli containerd.io docker-buildx-plugin docker-compose-plugin); then
        rm -f /etc/apt/sources.list.d/docker.list
        fail "installing Docker from Docker's repository failed; install Docker with Compose yourself, then run this again"
      fi
      ;;
    dnf)
      case "$ID" in
        fedora) repo=fedora ;;
        rhel) repo=rhel ;;
        *) case " $ID_LIKE " in
             *" rhel "* | *" centos "*) repo=centos ;;
             *) fail "Docker doesn't publish packages for ${PRETTY_NAME:-this system}: install Docker with Compose yourself, then run this again" ;;
           esac ;;
      esac
      url="https://download.docker.com/linux/$repo/docker-ce.repo"
      if dnf --version 2>/dev/null | grep -q '^dnf5'; then
        pm_install dnf5-plugins
        dnf config-manager addrepo --overwrite --from-repofile="$url" >/dev/null
      else
        pm_install dnf-plugins-core
        dnf config-manager --add-repo "$url" >/dev/null
      fi
      if ! (pm_install docker-ce docker-ce-cli containerd.io docker-buildx-plugin docker-compose-plugin); then
        rm -f /etc/yum.repos.d/docker-ce.repo
        fail "installing Docker from Docker's $repo repository failed; install Docker with Compose yourself, then run this again"
      fi
      ;;
    pacman) pm_install docker docker-compose docker-buildx ;;
  esac
}

install_prereqs() {
  if has docker && docker compose version >/dev/null 2>&1; then
    step "Docker is installed"
  else
    step "Installing Docker (with $pm)"
    install_docker_packages
  fi
  systemctl enable --now docker >/dev/null 2>&1 || true
  if ! has docker || ! docker compose version >/dev/null 2>&1; then
    fail "Docker with Compose isn't working after installing it; see: docker compose version"
  fi
  if ! docker info >/dev/null 2>&1; then
    [ -d "/usr/lib/modules/$(uname -r)" ] || fail "the kernel was upgraded while installing, and Docker can't start until this server reboots: reboot, then run this again"
    fail "the Docker daemon isn't running; see: systemctl status docker"
  fi
  has curl || { step "Installing curl"; pm_install curl; }
  has git || { step "Installing git (houston deploy reads the checkout)"; pm_install git; }
  if ! has sshd && [ ! -x /usr/sbin/sshd ]; then
    step "Installing OpenSSH server (Kamal deploys to this host over SSH)"
    case "$pm" in apt | dnf) pm_install openssh-server ;; pacman) pm_install openssh ;; esac
  fi
  if ! has ssh; then
    case "$pm" in apt) pm_install openssh-client ;; dnf) pm_install openssh-clients ;; pacman) pm_install openssh ;; esac
  fi
  systemctl enable --now ssh >/dev/null 2>&1 || systemctl enable --now sshd >/dev/null 2>&1 || true
}

check_ssh() {
  home=$(getent passwd houston | cut -d: -f6)
  if ! out=$(su houston -c "ssh -o BatchMode=yes -o ConnectTimeout=10 -o StrictHostKeyChecking=no -o UserKnownHostsFile=/dev/null -o LogLevel=ERROR -i '$home/.ssh/id_ed25519' houston@127.0.0.1 true" 2>&1); then
    fail "houston can't SSH to this host, which Kamal needs: $out (is the SSH server running and allowing key logins?)"
  fi
}

host_address() {
  hostname -I 2>/dev/null | awk '{print $1}' | grep . && return
  ip -4 route get 1.1.1.1 2>/dev/null | awk '{for (i = 1; i < NF; i++) if ($i == "src") { print $(i + 1); exit }}'
}

create_user() {
  if ! id houston >/dev/null 2>&1; then
    step "Creating the houston user"
    useradd --create-home --shell "$(command -v bash || echo /bin/sh)" houston
  fi
  usermod -aG docker houston
  home=$(getent passwd houston | cut -d: -f6)
  install -d -m 700 -o houston -g houston "$home/.ssh"
  if [ ! -f "$home/.ssh/id_ed25519" ]; then
    su houston -c "ssh-keygen -q -t ed25519 -N '' -C houston@$(uname -n) -f '$home/.ssh/id_ed25519'"
  fi
  authorize_key "$home"
}

authorize_key() {
  pub=$(cat "$1/.ssh/id_ed25519.pub")
  entry="from=\"127.0.0.1,::1\",no-agent-forwarding,no-X11-forwarding $pub"
  keys="$1/.ssh/authorized_keys"
  touch "$keys"
  if ! grep -qxF "$entry" "$keys"; then
    { grep -vF "$pub" "$keys" || true; say "$entry"; } >"$keys.new"
    mv "$keys.new" "$keys"
  fi
  chown houston:houston "$keys"
  chmod 600 "$keys"
}

random() { head -c 48 /dev/urandom | base64 | tr -d '\n/+='; }

write_env() {
  install -d -m 755 "$HOUSTON_DIR"
  if [ -f "$HOUSTON_DIR/.env" ]; then
    step "Keeping the existing secrets in $HOUSTON_DIR/.env"
  else
    step "Generating secrets in $HOUSTON_DIR/.env"
    umask 077
    {
      say "# Generated by the Houston installer. Losing these locks away every encrypted secret."
      say "SECRET_KEY_BASE=$(random)$(random)"
    } >"$HOUSTON_DIR/.env"
    umask 022
  fi
  if ! grep -q '^ENCRYPTION_KEYS=' "$HOUSTON_DIR/.env"; then
    say "ENCRYPTION_KEYS=$(head -c 32 /dev/urandom | base64)" >>"$HOUSTON_DIR/.env"
  fi
  if ! grep -q '^HOUSTON_RUNNER_TOKEN=' "$HOUSTON_DIR/.env"; then
    say "HOUSTON_RUNNER_TOKEN=$(random)" >>"$HOUSTON_DIR/.env"
  fi
  chmod 600 "$HOUSTON_DIR/.env"
}

write_runner_token() {
  home=$(getent passwd houston | cut -d: -f6)
  install -d -m 700 -o houston -g houston "$home/.config" "$home/.config/houston"
  umask 077
  sed -n 's/^HOUSTON_RUNNER_TOKEN=//p' "$HOUSTON_DIR/.env" >"$home/.config/houston/runner-token"
  umask 022
  chown houston:houston "$home/.config/houston/runner-token"
  chmod 600 "$home/.config/houston/runner-token"
}

install_cli() {
  out=$(mktemp -d)
  if [ -n "$HOUSTON_VERSION" ]; then
    step "Installing the houston CLI $HOUSTON_VERSION"
    fetch_asset SHA256SUMS "$out/SHA256SUMS"
    fetch_asset "houston-linux-$arch" "$out/houston-linux-$arch"
    if ! (cd "$out" && grep " houston-linux-$arch\$" SHA256SUMS | sha256sum -c --status); then
      rm -rf "$out"
      fail "houston-linux-$arch doesn't match the release's SHA256SUMS; nothing was installed"
    fi
  else
    step "Building the houston CLI from $HOUSTON_SOURCE"
    sha=$(source_sha)
    docker build --quiet --target release --build-arg VERSION="source-$(printf '%.7s' "$sha")" --output "type=local,dest=$out" "$HOUSTON_SOURCE" >/dev/null
  fi
  install -m 755 "$out/houston-linux-$arch" /usr/local/bin/houston
  ln -sf houston /usr/local/bin/hou
  rm -rf "$out"
  docker pull --quiet "$KAMAL_IMAGE" >/dev/null
}

runner_services() {
  i=1
  while [ "$i" -le "$RUNNERS" ]; do
    name="houston-runner-$i"
    cat <<RUNNER
  $name:
    image: $RUNNER_IMAGE
    pull_policy: never
    restart: unless-stopped
    user: "$houston_uid:$houston_gid"
    group_add:
      - "$docker_gid"
    environment:
      HOME: $houston_home
      HOUSTON_URL: http://mission-control:80
      HOUSTON_TOKEN: \${HOUSTON_RUNNER_TOKEN}
      DOCKER_CONFIG: /var/lib/houston/runners/$name/.docker
    command: ["houston", "runner", "--name", "$name", "--workspace", "/var/lib/houston/runners/$name"]
    volumes:
      - /var/run/docker.sock:/var/run/docker.sock
      - /usr/local/bin/houston:/usr/local/bin/houston:ro
      - /etc/passwd:/etc/passwd:ro
      - /etc/group:/etc/group:ro
      - $houston_home/.ssh:$houston_home/.ssh:ro
      - /var/lib/houston/runners/$name:/var/lib/houston/runners/$name

RUNNER
    i=$((i + 1))
  done
}

choose_bind() {
  bind_unknown=""
  if [ -n "$HOUSTON_BIND" ]; then
    bind=$HOUSTON_BIND
  elif [ ! -f "$HOUSTON_DIR/compose.yml" ]; then
    bind=0.0.0.0
  else
    case "$(compose run --rm --no-deps -T mission-control task port 2>/dev/null)" in
      open) bind=0.0.0.0 ;;
      closed) bind=127.0.0.1 ;;
      *) bind=127.0.0.1 bind_unknown=1 ;;
    esac
  fi
}

probe_address() { if [ "$bind" = 0.0.0.0 ]; then echo 127.0.0.1; else echo "$bind"; fi; }

front_cpus() {
  cores=$(nproc 2>/dev/null || getconf _NPROCESSORS_ONLN 2>/dev/null || echo 4)
  share=$((cores / 4))
  [ "$share" -ge 1 ] || share=1
  echo "$share"
}

cap_proxy() {
  docker inspect kamal-proxy >/dev/null 2>&1 || return 0
  docker update --cpus "$(front_cpus)" kamal-proxy >/dev/null 2>&1 || say "Couldn't set kamal-proxy's share of the cores; the next deploy will."
}

write_compose() {
  docker_gid=$(getent group docker | cut -d: -f3)
  houston_uid=$(id -u houston)
  houston_gid=$(id -g houston)
  houston_home=$(getent passwd houston | cut -d: -f6)
  tunnel_cpus=$(front_cpus)
  step "Writing $HOUSTON_DIR/compose.yml"
  printf '%s\n' "# Written by the Houston installer; rerunning it rewrites this file." >"$HOUSTON_DIR/compose.yml"
  cat >>"$HOUSTON_DIR/compose.yml" <<EOF
name: houston

services:
  mission-control:
    image: $IMAGE
    restart: unless-stopped
    env_file: .env
    environment:
      HOUSTON_TUNNEL_TOKEN_PATH: /houston/tunnel-token
      HOUSTON_RUNNERS: "$RUNNERS"
      HOUSTON_TOOLS_IMAGE: $IMAGE
      HOUSTON_RUNNER_IMAGE: $RUNNER_IMAGE
      HOUSTON_KAMAL_HOME: $houston_home/.kamal
    ports:
      - "\${HOUSTON_BIND:-127.0.0.1}:3000:80"
    group_add:
      - "$docker_gid"
    volumes:
      - mission-control-data:/data
      - houston-config:/houston
      - /var/run/docker.sock:/var/run/docker.sock

  cloudflared:
    image: $CLOUDFLARED_IMAGE
    restart: unless-stopped
    cpus: "$tunnel_cpus"
    user: "1000:1000"
    command: ["tunnel", "--no-autoupdate", "run", "--token-file", "/houston/tunnel-token"]
    volumes:
      - houston-config:/houston:ro
    networks:
      - default
      - kamal

  registry:
    image: $REGISTRY_IMAGE
    restart: unless-stopped
    ports:
      - "127.0.0.1:5000:5000"
    environment:
      REGISTRY_STORAGE_DELETE_ENABLED: "true"
    volumes:
      - registry-data:/var/lib/registry

$(runner_services)
volumes:
  mission-control-data:
  houston-config:
  registry-data:

networks:
  kamal:
    external: true
EOF
}

fetch_images() {
  if [ -n "$HOUSTON_VERSION" ]; then
    release_images
    step "Pulling Houston $HOUSTON_VERSION"
    if [ -n "$HOUSTON_GITHUB_TOKEN" ]; then
      trap 'docker logout "$HOUSTON_REGISTRY" >/dev/null 2>&1 || true' EXIT
      trap 'exit 130' INT
      trap 'exit 143' TERM
      printf '%s' "$HOUSTON_GITHUB_TOKEN" | docker login "$HOUSTON_REGISTRY" -u houston --password-stdin >/dev/null 2>&1 ||
        fail "couldn't log in to $HOUSTON_REGISTRY with HOUSTON_GITHUB_TOKEN (it needs read:packages)"
    fi
    pulled=1
    docker pull --quiet "$IMAGE" >/dev/null && docker pull --quiet "$RUNNER_IMAGE" >/dev/null || pulled=0
    [ -z "$HOUSTON_GITHUB_TOKEN" ] || { docker logout "$HOUSTON_REGISTRY" >/dev/null 2>&1 || true; trap - EXIT INT TERM; }
    [ "$pulled" = 1 ] || fail "couldn't pull $IMAGE and $RUNNER_IMAGE"
  else
    sha=$(source_sha)
    step "Building Mission Control from $HOUSTON_SOURCE"
    docker build --quiet --target production --build-arg HOUSTON_SOURCE_SHA="$sha" -t "$IMAGE" -f "$HOUSTON_SOURCE/mission_control/Dockerfile" "$HOUSTON_SOURCE" >/dev/null
    step "Building the runner image"
    docker build --quiet -t "$RUNNER_IMAGE" -f "$HOUSTON_SOURCE/install/runner.Dockerfile" "$HOUSTON_SOURCE/install" >/dev/null
  fi
}

start() {
  docker network inspect kamal >/dev/null 2>&1 || docker network create kamal >/dev/null
  i=1
  while [ "$i" -le "$RUNNERS" ]; do
    install -d -m 750 -o houston -g houston /var/lib/houston /var/lib/houston/runners "/var/lib/houston/runners/houston-runner-$i"
    i=$((i + 1))
  done
  compose create --quiet-pull >/dev/null 2>&1 || compose create
  docker run --rm --user root --entrypoint chown -v houston_houston-config:/houston "$IMAGE" 1000:1000 /houston
  step "Starting Houston"
  compose up -d --remove-orphans >/dev/null 2>&1 || compose up -d --remove-orphans
  cap_proxy

  runners=""
  i=1
  while [ "$i" -le "$RUNNERS" ]; do
    runners="$runners houston-runner-$i"
    i=$((i + 1))
  done
  compose up -d --no-deps --force-recreate $runners >/dev/null 2>&1 || compose up -d --no-deps --force-recreate $runners

  tries=0
  until curl -fs -o /dev/null "http://$(probe_address):3000/up"; do
    tries=$((tries + 1))
    [ "$tries" -lt 90 ] || fail "Mission Control didn't come up; see: docker compose -f $HOUSTON_DIR/compose.yml logs mission-control"
    sleep 2
  done
}

setup_left() {
  case "$(compose exec -T mission-control /app task setup 2>/dev/null)" in
    cloudflare) echo "Cloudflare and backup storage" ;;
    storage) echo "backup storage" ;;
  esac
}

report() {
  address=$(host_address || true)
  if [ "$bind" = 0.0.0.0 ]; then url="http://${address:-<this server>}:3000"; else url="http://$bind:3000"; fi
  if code=$(compose exec -T mission-control /app task setup-code 2>/dev/null); then
    say ""
    say "Houston $(installed_version) is running."
    say "Finish setup at  $url"
    say "Setup code       $code"
    [ "$bind" = 0.0.0.0 ] && say "Port 3000 is plain HTTP, open to your network for setup. Once admin.<your base domain> works, you can close it in Settings › Security."
  elif left=$(setup_left) && [ -n "$left" ]; then
    say ""
    say "Houston $(installed_version) is running."
    say "Finish setup at  $url: sign in, then $left."
    [ "$bind" = 0.0.0.0 ] && say "Port 3000 is plain HTTP, open to your network for setup. Once admin.<your base domain> works, you can close it in Settings › Security."
  else
    say ""
    say "Houston $(installed_version) is running. Setup is already complete. Sign in at https://admin.<your base domain>."
    if [ "$bind" = 0.0.0.0 ]; then
      say "Port 3000 is open to your network, over plain HTTP. Close it in Settings › Security (or: houston port close), especially on a server with a public address."
      return 0
    fi
  fi
  if [ "$bind" = 127.0.0.1 ]; then
    say "Port 3000 answers only on this server. From another machine: ssh -L 3000:127.0.0.1:3000 <you>@${address:-<this server>}, then open http://localhost:3000."
  fi
  if [ -n "${bind_unknown:-}" ]; then
    say "Couldn't ask Mission Control for the choice in Settings › Security, so port 3000 is closed to the network. Open it there, or run this installer again with HOUSTON_BIND=0.0.0.0."
  fi
}

[ -n "${HOUSTON_INSTALL_LIB:-}" ] && return 0 2>/dev/null

check_system
install_prereqs
fetch_images
create_user
check_ssh
write_env
write_runner_token
choose_bind
write_compose
install_cli
start
report
