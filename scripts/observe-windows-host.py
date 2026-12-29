"""Host-only Windows preflight. Never execute commands supplied by a task."""
import base64
import datetime
import hashlib
import json
import os
from pathlib import Path
import re
import subprocess
import sys
import tempfile

# No repository checkout, private directory traversal, VM creation or installation.
PROBE = r"""
$ErrorActionPreference = 'Stop'
if ($env:OS -ne 'Windows_NT') { exit 2 }
$hv = 'unknown'
try {
    $feature = Get-CimInstance Win32_OptionalFeature -Filter "Name='Microsoft-Hyper-V-All'"
    if ($feature.InstallState -eq 1) { $hv = 'enabled' }
    if ($feature.InstallState -eq 2) { $hv = 'disabled' }
} catch {}
$tools = @(Get-Command Get-VM,VBoxManage,vmrun,qemu-system-x86_64 -ErrorAction SilentlyContinue).Count -gt 0
$runner = @(Get-Process -Name clickvibe-runner -ErrorAction SilentlyContinue).Count -gt 0
$image = 'not-seen'
foreach ($dir in @('C:\VMs','D:\VMs',"$env:PUBLIC\Documents\Hyper-V\Virtual hard disks")) {
    try {
        if ((Test-Path -LiteralPath $dir -PathType Container) -and
            (Get-ChildItem -LiteralPath $dir -File | Where-Object { $_.Extension -in '.vhd','.vhdx','.vdi','.vmdk','.qcow2' } | Select-Object -First 1)) {
            $image = 'found'
            break
        }
    } catch { $image = 'unknown' }
}
@{hyperv=$hv; vm_tools=$tools; image=$image; runner=$runner} | ConvertTo-Json -Compress
"""


def observe(config, alias, device, scope):
    if not re.fullmatch(r"[A-Za-z0-9][A-Za-z0-9_-]{0,62}", alias):
        raise ValueError("invalid SSH alias")
    if not re.fullmatch(r"[\w-]{1,40}", device):
        raise ValueError("invalid public device label")
    project, repo, issue = (scope[k] for k in ("project", "repo", "issue"))
    if not all(isinstance(v, str) and v and "\0" not in v for v in (project, repo, issue)):
        raise ValueError("invalid job scope")
    if not all(re.fullmatch("[a-f0-9]{64}", scope[k]) for k in ("digest", "feedback")):
        raise ValueError("missing job version")
    root = Path(json.loads(Path(config).read_text())["runtime"])
    if not root.is_absolute() or not root.is_dir():
        raise ValueError("invalid runtime")
    key = hashlib.sha256("\0".join((project, repo, issue)).encode()).hexdigest()
    dest = root / (key + ".host.json")
    # A failed refresh must not present an earlier success as current.
    dest.unlink(missing_ok=True)
    encoded = base64.b64encode(PROBE.encode("utf-16-le")).decode("ascii")
    cmd = ["/usr/bin/ssh", "-T", "-n", "-a", "-x", "-oBatchMode=yes",
           "-oConnectTimeout=6", "-oStrictHostKeyChecking=yes", "-oUpdateHostKeys=no",
           "-oClearAllForwardings=yes", "-oControlMaster=no", "-S", "none", "--", alias,
           "powershell.exe -NoProfile -NonInteractive -EncodedCommand " + encoded]
    result = subprocess.run(cmd, capture_output=True, timeout=20, check=True)
    facts = json.loads(result.stdout)
    if (set(facts) != {"hyperv", "image", "runner", "vm_tools"} or
            facts["hyperv"] not in ("enabled", "disabled", "unknown") or
            facts["image"] not in ("not-seen", "found", "unknown") or
            not all(type(facts[k]) is bool for k in ("runner", "vm_tools"))):
        raise ValueError("invalid observation")
    receipt = dict(facts, device=device, digest=scope["digest"], feedback=scope["feedback"],
                   observed=datetime.datetime.now(datetime.timezone.utc).isoformat())
    with tempfile.TemporaryDirectory(dir=root) as staging:
        tmp = Path(staging) / "receipt"
        with tmp.open("x", encoding="utf-8") as f:
            os.fchmod(f.fileno(), 0o600)
            json.dump(receipt, f)
        os.replace(tmp, dest)
    print(json.dumps(facts))


if __name__ == "__main__":
    if len(sys.argv) != 4:
        sys.exit("usage: observe-windows-host.py RUNNER_JSON SSH_ALIAS PUBLIC_LABEL < scope.json")
    try:
        observe(*sys.argv[1:], json.load(sys.stdin))
    except (ValueError, KeyError, OSError, TypeError, subprocess.SubprocessError) as e:
        sys.exit("host observation unavailable (" + type(e).__name__ + ")")
