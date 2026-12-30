# Install ClickVibe and run your first issue

[中文版](install.zh-CN.md) · [Agent instructions](install-agent.md) · [Agent 中文版](install-agent.zh-CN.md)

For a first trial, use one computer and a new directory. If you already have a Server, install just the Runner on the new machine and follow [Connect a remote Runner](#connect-a-remote-runner).

| Goal | Start here |
| --- | --- |
| Install on Ubuntu or build on another Linux distribution | [Linux](#linux) |
| Run everything on a Mac or add a Mac Runner | [macOS](#macos) |
| Run on a signed-in Windows 11 x64 desktop | [Windows](#windows) |
| Keep the repository on one computer and run development and checks on another | [Connect a remote Runner](#connect-a-remote-runner) |
| Use binaries you already have | [Configure a local project](#configure-a-local-project) → [Start the processes](#start-the-processes) → [Verify your first issue](#verify-your-first-issue) |

## Choose what to install

| Where | Programs and dependencies |
| --- | --- |
| Machine that holds the project | Server includes the web console and needs Git and the project repository. Run Backup here for offline backups and restores. |
| Each machine that executes work | Runner needs Git, a working model CLI, filesystem write isolation and the tools used by the project's checks. |
| Machine that handles discussions before issue creation | Install Intake and a model CLI. This guide runs Intake on the Server host, listening on loopback. Omit it if you already have issues ready to claim. |

**Use matching versions.** The [v1.37.0 release](https://github.com/ai-daming/clickvibe/releases/tag/v1.37.0) ships all four binaries for each supported platform: Linux x86_64, Apple silicon Macs (`darwin-arm64`) and Windows x64 (`-windows-amd64.exe`), with per-platform checksum files (`SHA256SUMS`, `SHA256SUMS-darwin-arm64`, `SHA256SUMS-windows-amd64`) plus `CONSOLE` and `REVISION`. For other versions, check the [release assets](https://github.com/ai-daming/clickvibe/releases) and use configuration examples from the matching version.

**The v1.37.0 release ships no init entry.** As of v1.37.0 the release assets contain only server, runner, intake and backup. Later publisher packages can include `clickvibe-init` as well; check the [release assets](https://github.com/ai-daming/clickvibe/releases) of the tag you use. The [download and install steps](#download-and-install-a-finished-package-no-build) target a release whose assets cover all five programs; v1.37.0 needs the short legacy note there. Use one release's binaries together; running programs from different releases is unverified.

**A blank machine that already has the binaries can start from the init entry.** Put the matching-platform programs in the install root's `bin` directory under their plain names — the same layout used throughout this guide — and run the entry from the install root with no arguments (the install root is the default; you can also name another directory when prompted). Run it from an already open terminal so prompts and results remain visible: on Linux or macOS run `./bin/clickvibe-init` from the install root; on Windows run `.\bin\clickvibe-init.exe` in PowerShell or `bin\clickvibe-init.exe` in cmd from the install root, rather than double-clicking the executable. It first recognizes programs already in the root or `bin/` and any earlier choice record, then verifies, per chosen service, Git, writable space, system architecture, the model CLI and the isolation facility (bubblewrap on Linux, sandbox-exec on macOS, MXC on Windows), reporting each missing component with its recovery step. If components are missing, it asks whether to prepare them now; the default is to skip (press Enter or answer `n`), and preparation runs only on an explicit `y` or `yes`. After the required components are ready, an authorization phase prepares or reuses `server.json`, `runner.json` and (only when selected) `intake.json`: a new installation confirms the first repository, role commands, optional Intake model command and only an explicitly confirmed repo-local commit identity; re-entry keeps already valid configuration, and joining an existing Server configures only the local Runner without overwriting an existing connection, identity or project authorization or changing global Git. A new `server.json` with no projects is reported as prepared with the first-repository import prerequisite, and its unusable Server startup command is withheld until that import exists. After everything is verified ready, the entry runs that import in the same session with the first repository the authorization step just verified (there is no second repository prompt; without a verified repository it imports nothing), previews the target branch, adoption labels, history scope and check suggestions and adopts them only after your explicit confirmation, registers the project idempotently, then starts or recognizes the selected services and reports the project, the Runner connection, the console URL and the session limits. Re-running with the recorded choices after the import recognizes the existing project from `server.json`, re-verifies configuration and repository access live, and recovers or restarts the service with the original configuration without another import confirmation or renewed billable role probes (the authorization report states that role readiness was not re-probed); a fresh first import keeps the full role verification. Once launch ran, no second manual startup command is printed, so a second Server writer is never invited. Closing this entry leaves the services running in the current login session; logging out (signing out on Windows) stops them, and a machine restart stops them too — no unattended background service is installed. Re-running the entry after a restart recognizes the configuration and starts the selected services again, while a still-running instance is recognized and reused instead of starting a second writer. Joining an existing Server ends after the Runner connection and role values: it imports nothing and starts no service in this entry (the first-repository import and service launch apply to a new installation that includes the local Server). The phase verifies repository read/pull or the existing Server connection, `CV_SERVER_TOKEN` identity and execution scope under the actual service identity: read and pull are reported separately, write permission is never probed and stays unknown, and no push, merge, close, claim, heartbeat or registration probe is used. The model CLI must already be logged in under the account the services will use; verifying the selected role tools (and optional Intake) performs read-only probe calls whose purpose and cost source are shown first, runs only after explicit confirmation, and is skipped with valid configuration kept when consent is declined or interrupted, or when configuration/identity cannot be verified. After an interruption, login failure, quota refusal or connection loss, re-run the entry from the same directory to resume: completed steps are re-verified, and tools you installed yourself are never overwritten. Exit codes: `0` required components, authorization and the post-ready import/launch ready; `4` a component, an authorization step or the post-ready import/launch needs action, or a verified tool directory cannot be placed on the service PATH so the startup commands are withheld (see the hints); `3` exited early (re-run to resume); `1` and `5` are a runtime error and steps not yet implemented in this build (an unimplemented import or launch entry is never reported as ready).

Create a fresh `cv-demo` directory on each machine. Put executables in its `bin` subdirectory and configuration files directly in `cv-demo`. Run the startup commands from `cv-demo`. Use a separate test account and repository for your first trial. Model tools and checks can execute local code, and model calls consume quota.

### Download and install a finished package (no build)

When the publisher provides a finished package, no source checkout or build is needed on the run host. Pick the release tag of that package (for example `v1.38.0`) and check that its assets cover all five programs including `clickvibe-init`. Download the five program files for your platform, the shared `CONSOLE` and `REVISION` files (Linux) and that platform's checksum manifest into one empty directory:

| Platform | Assets to download | Manifest |
| --- | --- | --- |
| Linux x86_64 | the five `-linux-amd64` files including `clickvibe-init`, plus `CONSOLE`, `REVISION` and `SHA256SUMS` | `SHA256SUMS` |
| macOS arm64 | the five `-darwin-arm64` files including `clickvibe-init`, plus `SHA256SUMS-darwin-arm64` | `SHA256SUMS-darwin-arm64` |
| Windows x64 | the five `-windows-amd64.exe` files including `clickvibe-init.exe`, plus `SHA256SUMS-windows-amd64` | `SHA256SUMS-windows-amd64` |

Run the block for your platform in the download directory. It first validates every download, checksum line and checksum, and every destination; only when all checks pass does it create the install root's `bin` directory and copy each program into it under its plain name. A failed run changes nothing, and a `bin` that already holds files is never touched.

**Linux x86_64 and macOS arm64**

```bash
(
  set -e
  version=v1.38.0        # the release tag of the package you downloaded
  platform=linux-amd64   # darwin-arm64 on an Apple silicon Mac
  manifest=SHA256SUMS    # SHA256SUMS-darwin-arm64 on the Mac
  hash() { sha256sum "$1" | cut -d ' ' -f1; }   # shasum -a 256 "$1" on the Mac
  roles='server runner intake backup init'
  for role in $roles; do
    src="clickvibe-$role-$version-$platform"
    if [ ! -e "$src" ]; then echo "missing download: $src" >&2; exit 1; fi
    want=$(grep -Ex "[0-9a-f]{64}  $src" "$manifest" | cut -d ' ' -f1)
    if [ -z "$want" ]; then echo "no checksum line for $src" >&2; exit 1; fi
    if [ "$(hash "$src")" != "$want" ]; then echo "checksum mismatch: $src" >&2; exit 1; fi
  done
  bin="$HOME/cv-demo/bin"
  for role in $roles; do
    if [ -e "$bin/clickvibe-$role" ]; then echo "refusing to overwrite $bin/clickvibe-$role" >&2; exit 1; fi
  done
  if [ -d "$bin" ] && [ -n "$(ls -A "$bin")" ]; then echo "refusing to fill the non-empty $bin" >&2; exit 1; fi
  mkdir -p "$bin"
  for role in $roles; do
    install -m 755 "clickvibe-$role-$version-$platform" "$bin/clickvibe-$role"
  done
)
```

**Windows x64 (PowerShell)**

```powershell
# Run in the download directory. Stop on any failure.
$version = 'v1.38.0'   # the release tag of the package you downloaded
$roles = 'server', 'runner', 'intake', 'backup', 'init'
$bin = "$HOME\cv-demo\bin"
$manifest = 'SHA256SUMS-windows-amd64'
# Phase 1: validate every download before touching the install directory.
foreach ($role in $roles) {
    $src = "clickvibe-$role-$version-windows-amd64.exe"
    if (-not (Test-Path -LiteralPath $src)) { throw "missing download: $src" }
    $pattern = '^[0-9a-f]{64}\s+' + [regex]::Escape($src) + '$'
    $lines = @(Select-String -LiteralPath $manifest -Pattern $pattern)
    if ($lines.Count -ne 1) { throw "expected exactly one checksum line for $src" }
    $expected, $name = $lines[0].Line.Trim() -split '\s+', 2
    if ((Get-FileHash -Algorithm SHA256 -LiteralPath $name).Hash -ne $expected) { throw "Checksum mismatch: $name" }
}
# Phase 2: install into a fresh bin only.
if (Test-Path -LiteralPath $bin) {
    if (Get-ChildItem -LiteralPath $bin) { throw "refusing to fill the non-empty $bin" }
} else {
    New-Item -ItemType Directory -Path $bin | Out-Null
}
foreach ($role in $roles) {
    Copy-Item -LiteralPath "clickvibe-$role-$version-windows-amd64.exe" -Destination (Join-Path $bin "clickvibe-$role.exe")
}
```

Stop at the first failure. When the five programs are in `bin`, run the installed entry from the install root `~/cv-demo` (`C:\Users\<you>\cv-demo` on Windows) as described above: `./bin/clickvibe-init` in bash, `.\bin\clickvibe-init.exe` in PowerShell or `bin\clickvibe-init.exe` in cmd.

**Legacy v1.37.0 (no init in the release).** The published v1.37.0 assets contain only the four pre-init programs. To install from that tag, download the four files for your platform plus its manifest into an empty directory, run the matching block above with `version=v1.37.0`, `init` removed from the role list and the platform block variables unchanged otherwise, then build `clickvibe-init` from the same source ([Build from source](#build-from-source)) and put it in the same `bin` directory.

### Build from source

Skip this section if you have the binaries. On a Linux or Mac build host, install [Git](https://git-scm.com/downloads), [Go](https://go.dev/dl/) (see [go.mod](../apps/go.mod) for the version) and [Node.js](https://nodejs.org/) with npm (see [.node-version](../.node-version) for the CI version). In a new working directory, run the following commands.

```bash
git clone --branch dev https://github.com/ai-daming/clickvibe.git
cd clickvibe/apps
git rev-parse HEAD
go version
node --version
npm --version
./build.sh
```

The [build script](../apps/build.sh) installs frontend dependencies, builds and embeds the web console, and creates `dist/clickvibe-{server,runner,intake,backup,init}`. No separate web service is required. For additional targets, run only the commands you need from the same `apps` directory. Record the commit printed above and check out that commit on any other build hosts.

```bash
GOOS=linux GOARCH=amd64 CGO_ENABLED=0 ./build.sh ./dist/linux-amd64
GOOS=darwin GOARCH=arm64 CGO_ENABLED=0 ./build.sh ./dist/darwin-arm64
GOOS=windows GOARCH=amd64 CGO_ENABLED=0 ./build.sh ./dist/windows-amd64
```

Copy just the programs for the destination machine. On `dev` builds, run each program with `-version` and check that all five report the same version. Building the frontend rewrites the embedded page, which can add `-dirty` to the version. Check the commit and local changes before distributing a build.

### Assemble a release package (publisher)

`apps/build.sh` only builds one target into a local `dist` directory. No repository script or workflow currently packages or uploads release assets, so a publisher assembles the set and its checksum manifests explicitly:

1. Build every supported target from the same commit; each directory then contains all five programs, including `clickvibe-init` (`.exe` on Windows):

   ```bash
   cd apps
   GOOS=linux GOARCH=amd64 CGO_ENABLED=0 ./build.sh ./dist/linux-amd64
   GOOS=darwin GOARCH=arm64 CGO_ENABLED=0 ./build.sh ./dist/darwin-arm64
   GOOS=windows GOARCH=amd64 CGO_ENABLED=0 ./build.sh ./dist/windows-amd64
   ```

2. Stage the release assets using the existing names: `clickvibe-<role>-v<version>-<platform>` for each of `server`, `runner`, `intake`, `backup` and `init`, appending `.exe` on Windows. Keep the shared `CONSOLE` and `REVISION` files.
3. Generate the per-platform manifests from the staged files so every binary, including `clickvibe-init`, is covered: `SHA256SUMS` for the Linux binaries plus `CONSOLE` and `REVISION`, `SHA256SUMS-darwin-arm64` and `SHA256SUMS-windows-amd64` for those platforms' binaries. Confirm the staged files and manifests from the staging directory:

   ```bash
   sha256sum -c SHA256SUMS
   sha256sum -c SHA256SUMS-darwin-arm64
   sha256sum -c SHA256SUMS-windows-amd64
   ```

4. Upload all assets and manifests together for the tag. The customer's [download and install steps](#download-and-install-a-finished-package-no-build) then cover the initializer as well.

## Linux

These commands use Ubuntu. Check the architecture with `uname -m`. Both Server and Runner need Git. Only Runner needs bubblewrap. After installing packages, use a regular account for the remaining steps.

```bash
sudo apt update
sudo apt install git bubblewrap
git --version
/usr/bin/bwrap --ro-bind / / --unshare-pid --proc /proc --dev /dev -- /bin/true
mkdir -p "$HOME/cv-demo/bin"
```

The `bwrap` probe should exit with status 0. If it fails, see [Ubuntu isolation troubleshooting](operations.md). Keep isolation enabled and run the Runner as a regular user.

- **Local build.** From `apps`, run `cp dist/clickvibe-* "$HOME/cv-demo/bin/"` for the native build. If you built elsewhere, copy the appropriate target binaries to `~/cv-demo/bin` on the Linux host.
- **Linux x86_64 release.** Follow [Download and install a finished package](#download-and-install-a-finished-package-no-build): it verifies the chosen release and installs the five programs into `~/cv-demo/bin`. (v1.37.0 ships no `clickvibe-init`; see the legacy note there.)

Continue to [Configure a local project](#configure-a-local-project). For a long-running installation, see the [Ubuntu directory layout and migration notes in Chinese](../apps/README.md#ubuntu-安装目录与迁移) and the [operations guide](operations.md).

## macOS

Run these checks in Terminal. If Git is missing, run `xcode-select --install` and wait for the installation to finish. Runner needs the system copy of `sandbox-exec`.

```bash
uname -m
git --version
/usr/bin/sandbox-exec -p '(version 1) (allow default)' /usr/bin/true
mkdir -p "$HOME/cv-demo/bin"
```

**All components on this Mac.** [Build from source](#build-from-source) on the Mac, run `cp dist/clickvibe-* "$HOME/cv-demo/bin/"` from `apps` and [configure a local project](#configure-a-local-project).

**Mac as a remote Runner only.** If `uname -m` prints `arm64` and Server runs v1.37.0, download the binary and checksum file below from the [matching release](https://github.com/ai-daming/clickvibe/releases/tag/v1.37.0). Run these commands in the download directory. On success, [connect the remote Runner](#connect-a-remote-runner). For other versions or an Intel Mac, build locally from the matching source.

```bash
(
  set -e
  shasum -a 256 -c SHA256SUMS-darwin-arm64
  grep -Eqx "[0-9a-f]{64}  clickvibe-runner-v1.37.0-darwin-arm64" SHA256SUMS-darwin-arm64 || { echo "no checksum line for the Runner asset" >&2; exit 1; }
  dest="$HOME/cv-demo/bin/clickvibe-runner"
  if [ -e "$dest" ]; then echo "refusing to overwrite $dest" >&2; exit 1; fi
  install -m 755 clickvibe-runner-v1.37.0-darwin-arm64 "$dest"
)
```

## Windows

Use **Windows 11 x64, a signed-in standard user and local NTFS storage**. Open PowerShell on the desktop. Node.js inside the isolated environment may fail to initialize in a noninteractive SSH session. Operation as an unattended service, through sign-out, screen lock or reboot remains unverified.

If you have a finished package containing `clickvibe-init.exe`, install the roles with the Windows block in [Download and install a finished package](#download-and-install-a-finished-package-no-build), place `clickvibe-init.exe` in the same `bin`, then run it from the install root in an already open desktop terminal: `.\bin\clickvibe-init.exe` in PowerShell or `bin\clickvibe-init.exe` in cmd. Keep the terminal open to read its prompts and results instead of double-clicking the executable.

1. Install [Git for Windows](https://gitforwindows.org/). Install [Node.js](https://nodejs.org/) if you use npm to install MXC below. Reopen PowerShell.
2. Run the commands below. Copy the five `.exe` programs from the [build host's](#build-from-source) `dist/windows-amd64` directory into `bin`. Bring the required JSON examples from `apps/examples`. For a remote Runner, copy just the Runner and its configuration example.

```powershell
New-Item -ItemType Directory -Path "$HOME\cv-demo\bin" -Force
Set-Location "$HOME\cv-demo"
git --version
```

3. Only Runner needs the [Microsoft MXC SDK](https://github.com/microsoft/mxc). Install the tested version outside the project and Runner working directory. Keep the entire SDK directory.

```powershell
npm.cmd install --prefix "$HOME\cv-demo\tools" "@microsoft/mxc-sdk@1.3.0"
Get-ChildItem "$HOME\cv-demo\tools" -Recurse -Filter wxc-exec.exe | Select-Object FullName
```

4. Add the **directory containing the x64 copy** of `wxc-exec.exe` to your user `Path`. Search for “Edit environment variables for your account”, select “Path”, then “New”. Reopen a standard PowerShell window and verify that it finds the executable. If it does not, check the SDK location and your user path.

```powershell
Set-Location "$HOME\cv-demo"
Get-Command wxc-exec.exe
.\bin\clickvibe-runner.exe -version
```

Continue to [Configure a local project](#configure-a-local-project) or [Connect a remote Runner](#connect-a-remote-runner). The [Windows acceptance report in Chinese](design/windows-native-stage5-acceptance.zh-CN.md) lists tested configurations and limitations.

## Configure a local project

Use this layout for the single-machine trial. Enter absolute paths in the configuration files. ClickVibe manages the data and runtime directories when it runs.

```text
cv-demo/
├── bin/            Executables (.exe on Windows)
├── server.json     Project, listener and approval settings
├── intake.json     Optional discussion settings
├── runner.json     Models and local runtime directory
├── demo/           Sample Git repository
├── data/           Server data
└── runtime/        Runner working directory
```

### Set up the model CLI

The [Runner](../apps/examples/runner.json) and [Intake](../apps/examples/intake.json) examples use [Codex CLI](https://developers.openai.com/codex/cli/). Install it and sign in as the user who will run each process. With npm, run `npm install -g @openai/codex` (use `npm.cmd` in PowerShell), then `codex login` and `codex login status`. On Windows, inspect `Get-Command codex -All`. If a script wrapper cannot pass arguments intact, set the first element of each command array to the absolute path to the native `codex.exe`. Only the Runner configuration understands `--sandbox runner`. Keep it out of direct Codex invocations and Intake settings.

To use Pi for Runner, save the [Pi example](../apps/examples/runner-pi.json) as `runner.json`. Verify that `pi` is available and that your account has access to the provider and model for all three roles. Configure the Intake model separately. The [Windows Pi trial in Chinese](design/windows-runner-stage2-acceptance.zh-CN.md) documents the shell used for one real issue. Verify each CLI and model combination you plan to use.

### Local tool and CLI paths

`runner.json` may declare two optional local path lists, reported by the Runner's capability heartbeat (hooks, versions, sandbox launchability and each CLI's available models). Both accept absolute paths or `~/`-anchored paths and are resolved on the Runner only — the configured path itself is never sent to the Server; reports correlate with your declarations by list order.

- `toolchain_paths` — development-tool directories such as `~/tools/jdk-21/bin`. Each is probed for supported tools (`go`, `java`, `node`, `git`, …) and their versions; a directory is never treated as an AI CLI.
- `cli_paths` — an AI CLI binary or a directory holding one, such as `~/.local/bin/codex`. A known `claude` / `codex` / `pi` binary here resolves into that CLI's own probe and takes precedence over `PATH`.

```json
"toolchain_paths": ["~/tools/jdk-21/bin"],
"cli_paths": ["~/.local/bin/codex"]
```

An invalid, missing or unreadable declaration is reported as `unavailable` with the fixed `path-invalid` reason at its index; it never blocks startup or the heartbeat. `claude`, `codex` and `pi` on `PATH` are probed automatically, and each CLI's launchability is checked inside the real Runner sandbox (`sandbox-exec` on macOS, `bwrap` on Linux) — a CLI the sandbox cannot launch is reported `unavailable` with `sandbox-refused` and no version.

### Create a sample on the Server host

Run `cd "$HOME/cv-demo"` on Linux or macOS, or `Set-Location "$HOME\cv-demo"` on Windows. Make sure no project named `demo` exists here. These commands set a Git identity only in the sample repository. Keep the existing identity when connecting a real project.

```sh
git init -b main demo
git -C demo config user.name "ClickVibe Demo"
git -C demo config user.email "demo@example.invalid"
git -C demo commit --allow-empty -m "Initial commit"
git -C demo status --short
```

The last command should print nothing. Get the absolute directory with `pwd` or `Get-Location`. Save each configuration as UTF-8 JSON without a BOM or a trailing `.txt` extension. For a source build, copy the files from `apps/examples/`. For v1.37.0, download the raw files from the [matching examples](https://github.com/ai-daming/clickvibe/tree/v1.37.0/apps/examples).

| File | Location and settings |
| --- | --- |
| [server.json](../apps/examples/server.json) | In `cv-demo` on the Server host, point `data_dir` to the `data` directory and `projects[0].path` to the new `demo` repository. Keep `kind: local`, `base: main` and `manual: false`. |
| [runner.json](../apps/examples/runner.json) | In `cv-demo` on each Runner host, set `runtime` to the absolute path of its own `cv-demo/runtime`. For a single machine, keep `server` at `http://127.0.0.1:8787`. |
| [intake.json](../apps/examples/intake.json) | In `cv-demo` on the Intake host, the default listener `127.0.0.1:8788` must match `intake.url` in `server.json`. Point `server` back to Server. |

For example, `data_dir` might be `/home/alice/cv-demo/data`, `/Users/alice/cv-demo/data` or `C:/Users/Alice/cv-demo/data`. Use actual paths throughout. Avoid `~` and `$HOME` in JSON. Keep the repository, Server data and Runner runtime separate. The example `checks` only test patch formatting. For real projects use test commands that work on every eligible Runner.

**Keep Intake for your first issue if you want to create it through a discussion.** If you already have eligible issues, you can remove the entire `intake` field and its preceding comma from `server.json`. Omit the Intake process, token and corresponding prompts below. Intake reads materials through Server. Prefer a separate account with its own executable, configuration and model login, without project Git credentials.

## Start the processes

Use a password manager to generate and save three distinct random values. Give each process only its own credentials. Keep secrets out of configuration examples and command arguments. Open three new terminals. The processes run in the foreground, and the prompts hide your input.

| Value | Server | Intake | Runner |
| --- | --- | --- | --- |
| `CV_ADMIN_PASSWORD` | Console password | — | — |
| `CV_SERVER_TOKEN` | Execution token | — | Same as Server |
| `CV_INTAKE_TOKEN` | Discussion token | Same as Server | — |

**Console login is optional and off by default.** Without `console_login` in `server.json`, anyone who can reach the console can use it without credentials and no browser authentication popup appears. An open-console visitor keeps an ordinary browser-session identity: proposer and approval rules still bind actions to their original conversations. Only a caller that sends exactly the configured Basic credentials (`admin` username and `CV_ADMIN_PASSWORD`) acts with the console operator's authority — the cross-issue, cross-channel body-decision override — so existing CLI automation keeps working; unverified credentials grant nothing and are never forwarded to the desk. Set `"console_login": true` together with an explicit `admin` username to require the in-site login page: sign in with that username and `CV_ADMIN_PASSWORD`; unauthenticated or wrong-credential access cannot use console features or their endpoints. Enabling the login requires both console credentials, and `CV_ADMIN_PASSWORD` must always differ from `CV_SERVER_TOKEN`; with the switch off, no console credentials are needed to boot.

### Bash on Linux and macOS

In each terminal, run `bash`, then `cd "$HOME/cv-demo"`. Confirm the account and working directory. Run only the block for that window. Without Intake, omit the entire line that reads `CV_INTAKE_TOKEN` in window 1 and skip window 2.

**Window 1 · Server**

```bash
(
  unset CV_ADMIN_PASSWORD CV_SERVER_TOKEN CV_INTAKE_TOKEN
  read -rsp 'CV_ADMIN_PASSWORD: ' CV_ADMIN_PASSWORD; echo
  read -rsp 'CV_SERVER_TOKEN: ' CV_SERVER_TOKEN; echo
  read -rsp 'CV_INTAKE_TOKEN: ' CV_INTAKE_TOKEN; echo
  export CV_ADMIN_PASSWORD CV_SERVER_TOKEN CV_INTAKE_TOKEN
  exec ./bin/clickvibe-server -config server.json
)
```

**Window 2 · Intake**

```bash
(
  unset CV_ADMIN_PASSWORD CV_SERVER_TOKEN CV_INTAKE_TOKEN
  read -rsp 'CV_INTAKE_TOKEN: ' CV_INTAKE_TOKEN; echo
  export CV_INTAKE_TOKEN
  exec ./bin/clickvibe-intake -config intake.json
)
```

**Window 3 · Runner**

```bash
(
  unset CV_ADMIN_PASSWORD CV_SERVER_TOKEN CV_INTAKE_TOKEN
  read -rsp 'CV_SERVER_TOKEN: ' CV_SERVER_TOKEN; echo
  export CV_SERVER_TOKEN
  exec ./bin/clickvibe-runner -config runner.json
)
```

### PowerShell on Windows

Run this setup block in each new window. The temporary `Read-CvSecret` function hides your input. Close the window when the program exits. Without Intake, omit the line that assigns `$env:CV_INTAKE_TOKEN` in window 1 and skip window 2.

```powershell
Set-Location "$HOME\cv-demo"
Remove-Item Env:CV_ADMIN_PASSWORD, Env:CV_SERVER_TOKEN, Env:CV_INTAKE_TOKEN -ErrorAction SilentlyContinue
function Read-CvSecret([string]$Name) {
    $value = Read-Host $Name -AsSecureString
    return [System.Net.NetworkCredential]::new('', $value).Password
}
```

**Window 1 · Server**

```powershell
& {
    $env:CV_ADMIN_PASSWORD = Read-CvSecret 'CV_ADMIN_PASSWORD'
    $env:CV_SERVER_TOKEN = Read-CvSecret 'CV_SERVER_TOKEN'
    $env:CV_INTAKE_TOKEN = Read-CvSecret 'CV_INTAKE_TOKEN'
    .\bin\clickvibe-server.exe -config .\server.json
}
```

**Window 2 · Intake**

```powershell
& {
    $env:CV_INTAKE_TOKEN = Read-CvSecret 'CV_INTAKE_TOKEN'
    .\bin\clickvibe-intake.exe -config .\intake.json
}
```

**Window 3 · Runner**

```powershell
& {
    $env:CV_SERVER_TOKEN = Read-CvSecret 'CV_SERVER_TOKEN'
    .\bin\clickvibe-runner.exe -config .\runner.json
}
```

## Verify your first issue

1. On the Server host, open the [Server health check](http://127.0.0.1:8787/healthz) and, if enabled, the [Intake health check](http://127.0.0.1:8788/healthz). Expect `ok` from each. This only confirms that the processes are listening.
2. Sign in to the [console](http://127.0.0.1:8787/) with `admin` and `CV_ADMIN_PASSWORD`. In **运行态** (Runtime), confirm that the intended Runner is online with free capacity. Look for `demo` in the project list.
3. Open **需求会话** (Requirements discussion) for `demo` and send the request below. Review the project and scope in the draft, then explicitly confirm issue creation.

   > Add hello.txt at the repository root with a single line containing hello. Check the file contents and change only this file. Show me the issue draft first.

4. Check which machine claimed the issue, the work log, the independent review and the project checks. Answer questions in the issue. With the sample settings, the change merges automatically after independent review and required checks pass. If you set `manual: true` or the change matches a protected branch or path rule, inspect the current candidate diff and approve it only if it matches your request. If a required check fails, the merge is blocked. Check the issue status and check results for the reason.
5. After the issue closes, run `git -C demo show main:hello.txt` from `cv-demo` on the Server host. Expect `hello`. If the change has not landed, inspect the issue and check results before creating another issue.

## Connect a remote Runner

**Only one Server writes to a project repository.** Runner initiates the connection and fetches Git objects for each issue. There is no need for a shared drive or a copy of the project repository, admin password or Server configuration on the Runner. Project checks run on the machine that claims the work.

| Server | Runner | Setup |
| --- | --- | --- |
| Linux | macOS | Ubuntu x64 and an Apple silicon Mac can use the matching release files above. For long-running setups see [Mac tunnel and startup management](operations.md#8-run-a-remote-mac-runner-through-an-ssh-tunnel). |
| Linux or macOS | Windows | Start Runner from the signed-in desktop with MXC and local model tools. See the [Mac and Windows takeover tests in Chinese](design/windows-runner-stage4-acceptance.zh-CN.md). |
| Windows | macOS or Linux | Keep the repository, data, optional Intake and backups on the Windows side. See [Windows Server with Mac Runner delivery and restore results in Chinese](design/windows-native-stage5-acceptance.zh-CN.md). |
| macOS | Linux | Keep the project on the Mac. Install bubblewrap and project check tools on Linux. |

The same approach works for hosts running the same OS. The table describes role assignments. See the linked reports for the combinations actually tested.

1. **On the Server host**, configure the project and start Server and optional Intake. To verify remote execution, leave the local Runner stopped for now. Keep Server listening on `127.0.0.1:8787`.
2. **On the Runner host**, prepare the matching Runner, Git, isolation tools, [model CLI](#set-up-the-model-cli) and project dependencies. Save the [Runner example](../apps/examples/runner.json) in the local `cv-demo`. If the Server host already accepts SSH connections and permits forwarding, run this command in a separate terminal on the Runner host. Replace `user@server-host` with your SSH destination and leave the window open. Windows can use the OpenSSH client. Start the Windows Runner from the desktop even when using a tunnel.

   ```sh
   ssh -N -o ExitOnForwardFailure=yes -L 127.0.0.1:18787:127.0.0.1:8787 user@server-host
   ```

3. **Check connectivity.** Open the [forwarded health endpoint](http://127.0.0.1:18787/healthz) on the Runner host and expect `ok`. If SSH is unavailable, you can use an existing protected HTTPS endpoint and its base URL in the next step. Keep token-bearing HTTP traffic off the public internet.
4. **Edit the remote `runner.json` only.** Set `server` to `http://127.0.0.1:18787`, use a unique absolute local path for `runtime` and choose a recognizable `name` such as `mac-studio`. Keep the full `models` configuration. Follow the [Runner startup instructions](#start-the-processes) for its OS and enter the same `CV_SERVER_TOKEN` as Server.
5. **Verify the execution host.** Confirm the Runner name is online in the console. [Run a sample issue](#verify-your-first-issue) and check both the execution host and the merged result. Configure each additional Runner separately. Use checks that run on all eligible operating systems and avoid machine-specific paths.

## Troubleshooting and shutdown

| Symptom | First checks |
| --- | --- |
| Console unreachable or login fails | Read the Server output and check `/healthz`, port, absolute project path and whether another instance owns the data directory. Sign in with the admin password. |
| Runner offline | Check `/healthz` from the Runner host using its configured URL. If unreachable, check the tunnel. Otherwise check the execution token, version and local runtime directory. |
| Login works but discussion fails | Check Intake health, both copies of the discussion token, the model login and `intake.url`. Creating issues through discussions requires Intake. |
| Model or checks fail after a claim | Read the first failure in the issue. Check CLI access, quota, Git and dependencies as the Runner user. Check `bwrap`, `sandbox-exec` or `wxc-exec.exe`. On Windows, check script argument handling and directory junctions. |

Pause claims and wait for active tasks to finish and their records to be archived. Press Ctrl+C in the Runner, Intake and Server windows, in that order. Close the SSH tunnel last. Stopping the polling Runner alone can leave active Teams running. Before migration or upgrade, read the [offline backup and recovery instructions in Chinese](../apps/README.md#运行升级和恢复). Verify a restore in a separate empty directory and keep the original data.

See also the [configuration reference in Chinese](../apps/README.md), [remote Runner migration guide](migration-remote-runners.md), [Feishu setup in Chinese](design/feishu-bot-setup.md) and [operations guide](operations.md).
