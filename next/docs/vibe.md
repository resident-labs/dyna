# Install the isolated Mistral Vibe runtime

Install the official Linux `vibe-acp` **3.2.0** distribution once on the engine
host, as the user running Dyna and rootless Podman. The release contains a
launcher **and** a bundled Python runtime. Do not install a Python package,
change the CLI, put it in the base image, or copy it to compute hosts.

Set `host_data` to the engine's absolute `HostData` directory, not a room's
shared folder. Use a private directory on an executable filesystem, without
symlinks. This Bash recipe needs curl, GNU tar and coreutils. It refuses to
replace an installation and never runs the downloaded program.

```bash
(
  set -eu
  umask 077
  : "${host_data:?set host_data to the engine HostData directory}"
  test "$(realpath -e -- "$host_data")" = "$host_data"
  arch=$(uname -m)
  case "$arch" in
    x86_64) sum=ce794df91ba1ec189369e85405500424965c356104e0ba20e6ac865196565777 ;;
    aarch64) sum=e3293694474efe4a69226f29c3237cd6646a50f1ee9b87a5a5989dce694d08a0 ;;
    *) echo 'Unsupported Vibe host architecture' >&2; exit 1 ;;
  esac
  root="$host_data/vibe"
  test ! -L "$root"
  mkdir -p -- "$root"
  test ! -e "$root/3.2.0" && test ! -L "$root/3.2.0" || exit 1
  stage=$(mktemp -d "$root/.install-XXXXXXXX")
  trap 'rm -rf -- "$stage"' EXIT
  cd "$stage"
  curl -fsSL --proto '=https' -o release.tar.gz \
    "https://github.com/mistralai/mistral-vibe/releases/download/v3.2.0/vibe-acp-linux-$arch-3.2.0.tar.gz"
  printf '%s  release.tar.gz\n' "$sum" | sha256sum -c -
  mkdir release
  tar --no-same-owner -xzf release.tar.gz -C release
  test -x release/vibe-acp && test -d release/_internal || exit 1
  mv -Tn release "$root/3.2.0"
  test ! -e release
)
```

Keep sign-ins out of this tree. The owner imports a separate official CLI
sign-in, not a proxy key. Only the account's `.env` and `auth_mechanism.json`
are mounted read-only. The stored directory must be private (0700), with two
nonempty regular files (0600, owner only, no links). Never put their contents
in arguments, logs, posts, images or a room. Staging the release alone does
not activate an account or contact Mistral.

At activation the provider checks the complete mounted tree against the
architecture-specific digest in `box/provider/vibe.go` before reporting ready.
The supervisor verifies the read-only mounts and isolation on both sides of
that probe. The CLI has no compute workspace or direct network. Only an
attached, serving activation can open an HTTPS tunnel to `api.mistral.ai:443`.
No login or alternate service is enabled. On a failed check, keep the provider
held and verify the installation and private file permissions. Never update a
mounted release in place; a different release needs new pins and a fresh boot.

On a cold private home, Vibe 3.2.0 returns its built-in picker before its
account catalog arrives. Dyna gives a separate CLI up to 30 seconds to
publish its cache. This session receives no MCP servers or prompts. After it
exits, a fresh CLI opens the real session or loads the exact saved session.
Dyna accepts only an advertised selection whose current value, option value
and API model name all match the requested ID. If the CLI offers a different
model, choose an available ID explicitly. Dyna never substitutes an alias.
