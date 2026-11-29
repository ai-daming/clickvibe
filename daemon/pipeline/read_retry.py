"""Bounded retries and safe diagnostics for explicitly read-only operations."""
import logging
import re
import subprocess
import time


class ReadOperationError(Exception):
    def __init__(self,operation,reason,attempts,exit_code=None):
        self.operation,self.reason,self.attempts,self.exit_code=operation,reason,attempts,exit_code
        detail=f'{operation}失败：{reason}（尝试 {attempts} 次'
        if exit_code is not None: detail+=f'，退出码 {exit_code}'
        super().__init__(detail+'）')


def _safe_detail(text):
    text=re.sub(r'https?://[^\s\'\"]+', '[链接]',text,flags=re.I)
    text=re.sub(r'(?i)(token|password|authorization|api[_-]?key)(\s*[:=]\s*)[^\r\n]*',r'\1\2[隐藏]',text)
    text=re.sub(r'(?i)\bbearer\s+\S+', 'Bearer [隐藏]',text)
    lines=[line.strip() for line in text.splitlines() if line.strip()]
    return lines[-1][:200] if lines else ''


def _classify(exc):
    if isinstance(exc,subprocess.TimeoutExpired): return '连接或执行超时',True
    if isinstance(exc,FileNotFoundError): return '所需程序不存在',False
    stderr=getattr(exc,'stderr','') or ''
    if isinstance(stderr,bytes): stderr=stderr.decode('utf-8',errors='replace')
    text=stderr.lower()
    if re.search(r'\b402\b|insufficient_balance|no active credit bucket',text):
        return '上游服务额度不足，请恢复可用额度后重试',False
    if re.search(r'\b401\b|bad credentials|authentication failed|could not read username|invalid token',text):
        return '认证失败',False
    if re.search(r'\b403\b|permission denied|forbidden',text) and 'rate limit' not in text:
        return '权限不足或访问被拒绝',False
    if re.search(r'\b404\b|repository not found|not found',text):
        return '仓库、分支或资源不存在',False
    if 'could not resolve' in text or 'name resolution' in text or 'no such host' in text:
        return '域名解析失败',True
    if 'timed out' in text or 'timeout' in text or 'deadline exceeded' in text or 'operation too slow' in text:
        return '网络连接超时或传输过慢',True
    if re.search(r'\b429\b|\b5\d\d\b|rate limit|service unavailable|bad gateway',text):
        return '上游限流或暂时不可用',True
    if any(x in text for x in ('connection reset','connection refused','connection closed','network is unreachable',
                               'failed to connect','error connecting to','unable to access','proxy error',
                               'tls handshake','unexpected eof','expected flush')):
        return '网络连接中断或代理不可用',True
    detail=_safe_detail(stderr)
    return ('其他错误：'+detail if detail else '原因未能识别，请查看服务诊断记录'),False


def run_read(run,command,*,operation,before_retry=None,attempts=3,**kwargs):
    for attempt in range(1,attempts+1):
        try:
            return run(command,**kwargs)
        except (OSError,subprocess.SubprocessError) as exc:
            reason,retryable=_classify(exc)
            code=getattr(exc,'returncode',None)
            logging.warning('%s: %s; attempt=%s/%s; error=%s; exit=%s',operation,reason,attempt,attempts,type(exc).__name__,code)
            if not retryable or attempt==attempts:
                raise ReadOperationError(operation,reason,attempt,code) from exc
            if before_retry: before_retry()
            time.sleep(attempt)
