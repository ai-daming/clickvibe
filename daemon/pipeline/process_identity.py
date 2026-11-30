"""Identify a local process using its PID and recorded start time."""
import subprocess


def marker(pid):
    try:
        result=subprocess.run(['ps','-p',str(pid),'-o','lstart='],text=True,capture_output=True,timeout=5,check=True)
        value=result.stdout.strip()
        return value or None
    except (OSError,subprocess.SubprocessError):
        return None


def is_alive(pid, expected):
    if not expected: return False
    return marker(pid)==expected
