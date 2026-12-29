# Install ClickVibe with an agent

[中文版](install-agent.zh-CN.md) · [Manual installation](install.md) · [人工安装指南](install.zh-CN.md)

Send the request below and a link to this file to your installation agent. If a Server already exists, specify the destination host and say that you only need a Runner. Provide credentials through secure input.

> Follow this guide to install ClickVibe on this machine. Inspect the environment first and preserve existing services and data. For a first trial, use a separate local sample project. Verify the console and Runner after startup. Tell me how to access, stop and restart them. Check what I have authorized before running an issue with a real model.

## Determine the scope

Identify the role of each machine from the request, existing configuration and running services. Read the [installation guide from the same revision](install.md) alongside this file. If you received only a URL, resolve relative links from its containing directory. Use the commands for the target OS and configuration examples from the selected version.

| User goal | What to install | Evidence of success |
| --- | --- | --- |
| First trial on one machine | Create a separate directory and `demo` repository. Install Server, Runner and offline Backup. Add Intake to create issues through console discussions. | The console accepts a login, the project is visible and the intended Runner is online. Check Intake health if enabled. |
| Add an execution host to an existing Server | Install only Runner and its local dependencies. Preserve the repository and configuration on Server. | Verify connectivity from the new host and confirm its name, version and capacity in the console. |
| Host projects only | Install Server and Backup. Add Intake if needed. Identify the existing or planned Runner. | Verify Server and the configured processes. If there is no Runner, report that issues cannot execute yet. |
| Also run a first issue | Work in the authorized project with the agreed model and budget. Follow the existing review, checks and approval process. | The issue is complete and the target branch on the Server host contains the expected change. |

Keep sample initialization separate from onboarding an existing repository. For an upgrade or data migration, first check scope and rollback against the [migration guide](migration-remote-runners.md). Ask only for missing decisions or access that affect the host, role, authorized writes or credentials.

## Install

1. **Inspect the environment.** On each authorized host, check OS, CPU architecture, account, available space, installed programs, Git, model CLIs, project tools and ports. Use `uname -s -m` on Unix. On Windows use `Get-CimInstance Win32_OperatingSystem | Select-Object Caption,OSArchitecture` and check the desktop session. Identify who owns existing directories, processes and services. A health response from another instance cannot verify a new launch. Record only necessary, nonsensitive fields.
2. **Select the version.** Choose the [matching release assets](install.md#choose-what-to-install) and verify their checksums, or use one source commit for all targets. The [build script](../apps/build.sh) embeds the web console and produces all five programs. The v1.37.0 downloads cover all four binaries for each supported platform (Linux x64, Mac arm64, Windows x64) with per-platform checksum files; `clickvibe-init` is not published in any release yet and must be built from the same `dev` commit, unless the publisher provides a finished package containing it, which is verified with the same manifest and used without building (see [Download and install a finished package](install.md#download-and-install-a-finished-package-no-build)). On Windows, launch `clickvibe-init.exe` from an already open desktop terminal (`.\bin\clickvibe-init.exe` in PowerShell or `bin\clickvibe-init.exe` in cmd, from the install root), not by double-clicking. Record the version, source and verification result. Reuse a suitable existing installation and avoid overwriting running binaries.
3. **Install missing dependencies by role.** Server needs access to the local Git repository. Check the [model CLI](install.md#set-up-the-model-cli) and sign-in status as the account that runs each Runner or Intake. Only Runner needs the isolation and project check tools below. If a probe fails, diagnose it with isolation enabled.

| Runner platform | Check |
| --- | --- |
| [Linux](install.md#linux) | Run the guide's `/usr/bin/bwrap` probe as a regular user and check the exit status. On Ubuntu see [AppArmor troubleshooting](operations.md). |
| [macOS](install.md#macos) | Verify Git and `/usr/bin/sandbox-exec`. Check whether the Mac uses Apple silicon or Intel. |
| [Windows](install.md#windows) | Use a signed-in standard user on Windows 11 x64 with local NTFS. Confirm that `Get-Command wxc-exec.exe` finds the x64 MXC executable. Use a native CLI executable if a batch wrapper cannot preserve arguments. SSH-only access leaves desktop execution unverified. |

4. **Create or reuse configuration.** Follow [local project setup](install.md#configure-a-local-project). For a new install, copy the required examples to a fresh directory. Use absolute paths and UTF-8 JSON without a BOM. Back up existing configuration before changing only the requested fields. On a repeat run, confirm paths and project identity before initializing anything.
   - [Server](../apps/examples/server.json) is the only project writer. Check the repository, target branch, Git identity, checks and approval policy. Keep `manual: false` for the sample and `data_dir` outside the repository. Set `manual: true` if the user wants human approval for every merge.
   - Give each [Runner](../apps/examples/runner.json) its own local `runtime`, a recognizable `name` and the correct `server`. Preserve the full model arguments for all three roles. With the [Pi example](../apps/examples/runner-pi.json), confirm provider and model access.
   - Match the [Intake](../apps/examples/intake.json) listener to `intake.url` on Server and point `server` back to Server. Omit the configuration block, process and token if Intake is disabled.
5. **Connect and start.** Use loopback for a single machine. For [remote Runners](install.md#connect-a-remote-runner), use an existing HTTPS endpoint or an authorized SSH tunnel. Verify the forwarded `/healthz` from the Runner host. Give Runner only the execution token and keep the repository on Server. Follow the [startup instructions](install.md#start-the-processes) for the local roles. Record working directories and how to stop each process. Run Backup only for offline operations.

### Credentials and interactive steps

Use an authorized secret manager or have the user enter values in a local masked prompt. Give `CV_ADMIN_PASSWORD` only to Server. Share `CV_SERVER_TOKEN` only between Server and Runner, and `CV_INTAKE_TOKEN` only between Server and Intake. Use distinct values. Prevent credentials from leaking through inherited environments. Keep values out of JSON files, command arguments, chat and logs. If the model requires browser login, have the user sign in under the relevant account, then verify login status. Keep personal login directories on their original machines.

## Verify and hand over

- **Local services.** Request `/healthz` at the configured addresses. The defaults are `http://127.0.0.1:8787/healthz` for Server and `http://127.0.0.1:8788/healthz` for Intake. Expect `ok`. Verify console login, project and target branch.
- **Execution host.** In **运行态** (Runtime) or an authorized `GET /api/status` response, check the intended entry in `runners` for `name`, `online`, `version` and `capacity`. For a remote host, also verify its connection address. A heartbeat confirms connectivity only.
- **Real delivery.** [Run the first issue](install.md#verify-your-first-issue) only if the user authorized both model usage and sample writes. Verify the execution host, independent review, required checks and current candidate. With the sample settings, expect an automatic merge once review and required checks pass. If creating an issue through a requirements discussion, present the draft for user confirmation before creation. If project-wide approval is enabled or a protected branch or path rule applies, present the current candidate for user approval. After completion, run `git -C demo show main:hello.txt` on the Server host and expect `hello`. After an interruption, inspect the existing issue and branch before deciding how to resume.
- **Failure recovery.** Distinguish version, connectivity, authentication, isolation and project check failures. Record the failed step, redacted cause and what still works. If rollback is needed, stop only processes or tunnels started for this installation, restore configuration changed during this run and preserve existing services and user data.

For each machine, report the role, version, installation and configuration paths, console address and how to start and stop the processes. Separate passed, failed and unverified checks. Identify any pending user login or approval. Explain what stops when the terminal closes. Active Teams can continue after the polling Runner stops accepting work.
