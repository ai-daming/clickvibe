"""Durable review report rendering (#198; shared by Wave and final PR).

Renders the persisted ``review_reports`` data payload (the same dict stored
as JSON in the common store) into a structured Chinese Markdown report:
decision brief (verdict, breaker, scope audit, drift/checked state, block
cause) + findings + deterministic and real-runtime verification tables
(model claims kept DISTINCT from actually executed commands) + hotfix
actions. Private cwd/session-file paths are never rendered.
"""
import json
import sys
from datetime import datetime, timezone


def emit_review_event(event_file, pr, round_no, head, base, verdict):
    """One dated, numbered final-PR attempt observation (#192):
    ``stage='review'`` with the ACTUAL persisted verdict (APPROVE /
    CHANGES_REQUIRED / WAIT — a stale model claim never becomes APPROVE).
    ``detail`` is the round number string so the stats aggregator counts it
    like the legacy shell rounds (``detail.isdigit()``); pr/head/base and a
    real numeric ``ts`` ride at top level. Best-effort: a missing/unwritable
    event file never breaks the gate."""
    if not event_file:
        return
    record = {'stage': 'review', 'status': verdict, 'detail': str(round_no),
              'pr': pr, 'head': head, 'base': base,
              'ts': datetime.now(timezone.utc).timestamp()}
    try:
        with open(event_file, 'a', encoding='utf-8') as handle:
            handle.write(json.dumps(record, ensure_ascii=False) + '\n')
    except OSError as exc:
        print(f'WARN: review event unavailable: {exc}', file=sys.stderr)


def render_markdown(report):
    scope = report.get('scope') or {}
    drift = report.get('post_review_drift') or []
    approved = report.get('verdict') == 'APPROVE' and report.get('checked', True)
    lines = [f"# {report.get('wave_label') or 'Wave ' + str(report.get('wave'))}"
             f" 审查报告 round {report.get('round')}",
             '',
             '> **身份 / 模式**: Review Agent / exact-head diff review',
             f"> **head（冻结）**: `{scope.get('head')}`",
             f"> **diff base（wave parent）**: `{scope.get('diff_base')}`",
             f"> **run base**: `{scope.get('run_base')}`",
             f"> **契约指纹（store/legacy）**: `{scope.get('contract_fingerprint')}"
             f"` / `{scope.get('legacy_contract_fingerprint')}`",
             f"> **远端 base / coding base**: `{scope.get('remote_base')}` / "
             f"`{scope.get('coding_base')}`",
             f"> **任务/作业修订**: `{_json(scope.get('job_identity'))}`",
             '',
             '## 决策简报', '',
             f"- **结论**: {report.get('verdict')}"
             f"{'（已批准）' if approved else '（未批准/保持）'}",
             f"- **解析**: {report.get('parse_error') or '结构化证据有效'}",
             f"- **熔断**: {report.get('breaker') or '未报告'}",
             f"- **范围审计**: {report.get('scope_audit') or '未报告'}",
             f"- **漂移**: {('; '.join(drift)) if drift else '无'}"
             f"（checked={'true' if report.get('checked', True) else 'false'}）",
             f"- **保持/阻塞原因**: {report.get('hold_reason') or '无'}",
             f"- **阻塞**: {'是（max review rounds 耗尽）' if report.get('blocked') else '否'}",
             '',
             '## 发现', '']
    findings = report.get('findings') or []
    if findings:
        for index, finding in enumerate(findings, 1):
            if not isinstance(finding, dict):
                continue
            lines.append(f"### F{index} — [{finding.get('severity')}] "
                         f"{finding.get('summary')}")
            lines.append(f"- 文件: {', '.join(finding.get('files') or [])}")
            if finding.get('location'):
                lines.append(f"- 位置: {finding['location']}")
            if finding.get('contract_anchor'):
                lines.append(f"- 契约锚点: {finding['contract_anchor']}")
            lines.append('')
    else:
        lines += ['（无发现）', '']
    lines += ['## 验证（模型声称与实际执行分开记录）', '',
              '| 类别 | 命令 | 结果 |', '|---|---|---|']
    for check in report.get('checks') or []:
        lines.append(f"| 确定性检查 | `{check.get('name')}` "
                     f"| {check.get('status')} |")
    for test in report.get('claimed_tests') or []:
        lines.append(f"| 模型声称 | `{test.get('command')}` "
                     f"| {test.get('claimed_status')} |")
    for test in report.get('tests') or []:
        lines.append(f"| 实际执行 | `{test.get('command')}` "
                     f"| {test.get('status')} (exit={test.get('exit')}) |")
    lines += ['', f"**契约验收**: {report.get('contract_acceptance') or '未报告'}",
              f"**无相关自动化测试说明**: "
              f"{report.get('no_tests_reason') or '（未声明）'}", '']
    if report.get('unroutable'):
        lines += ['## 无法路由（已保持，不启动新会话）', '']
        for entry in report['unroutable']:
            lines.append(f"- {entry.get('file')}: {entry.get('reason')} "
                         f"（{entry.get('finding')}）")
        lines.append('')
    if report.get('hotfix'):
        lines += ['## 热修动作与阻塞记录', '']
        for action in report['hotfix']:
            lines.append(f"- round {action.get('round')}: chunk "
                         f"`{action.get('chunk')}` resumed="
                         f"{action.get('resumed')} head=`{action.get('head')}`")
        lines.append('')
    if report.get('blocked') or report.get('hold_reason'):
        hold_reason = report.get("hold_reason") or "max review rounds 耗尽"
        lines += [f"**阻塞原因**: {hold_reason}", '']
    return '\n'.join(lines) + '\n'


def _json(value):
    import json
    return json.dumps(value, ensure_ascii=False)
