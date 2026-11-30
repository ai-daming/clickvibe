import { PANEL_ID } from './panel-state.ts'

export const PANEL_CSS = `
.cv-panel-slot { --cv-review-primary: #8250df; --cv-review-bg: #fbefff; --cv-surface-subtle: var(--dsw-alias-bg-secondary, rgba(127, 127, 127, 0.06)); --cv-warn-bg: rgba(217, 119, 6, 0.1); --cv-error-bg: rgba(220, 38, 38, 0.09); --cv-success-bg: rgba(22, 163, 74, 0.1); }
body[data-ds-dark-theme] .cv-panel-slot { --cv-review-primary: #d2a8ff; --cv-review-bg: #3b254a; --cv-warn-bg: rgba(245, 158, 11, 0.14); --cv-error-bg: rgba(248, 113, 113, 0.14); --cv-success-bg: rgba(74, 222, 128, 0.14); }

#root.cv-panel-host-open { margin-right: calc(var(--dsh-sidebar-width, 0px) + var(--cv-sidebar-width, 0px)); width: calc(100% - var(--dsh-sidebar-width, 0px) - var(--cv-sidebar-width, 0px)); transition: margin-right var(--ds-transition-duration-slow, 200ms) var(--ds-ease-in-out, ease), width var(--ds-transition-duration-slow, 200ms) var(--ds-ease-in-out, ease); }
.cv-panel-slot { position: fixed; z-index: 50; top: 0; right: var(--dsh-sidebar-width, 0px); bottom: 0; width: var(--cv-sidebar-width); min-width: 0; overflow: visible; pointer-events: auto; transition: right var(--ds-transition-duration-slow, 200ms) var(--ds-ease-in-out, ease), width var(--ds-transition-duration-slow, 200ms) var(--ds-ease-in-out, ease); }
.cv-panel-slot[data-cv-mobile] { right: 0; width: 100vw; }
body[data-cv-panel-dragging] #root.cv-panel-host-open, body[data-cv-panel-dragging] .cv-panel-slot { transition: none; }
@media (prefers-reduced-motion: reduce) { #root.cv-panel-host-open, .cv-panel-slot { transition: none; } }

.cv-panel-resizer { position: absolute; z-index: 2; top: 0; bottom: 0; left: -5px; width: 10px; cursor: col-resize; touch-action: none; }
.cv-panel-resizer::after { content: ''; position: absolute; top: 50%; left: 50%; width: 4px; height: 36px; border-radius: 3px; background: var(--dsw-alias-label-caption); opacity: 0; transform: translate(-50%, -50%); transition: opacity 120ms ease; }
.cv-panel-resizer:hover::after, .cv-panel-resizer:focus-visible::after, .cv-panel-resizer[data-dragging]::after { opacity: .75; }

.cv-panel { width: 100%; height: 100%; display: flex; flex-direction: column; background: var(--dsw-alias-bg-base); border-left: 1px solid var(--dsw-alias-border-l2); box-sizing: border-box; font-size: var(--dsw-font-xs-13-font-size, 13px); color: var(--dsw-alias-label-primary); container-type: inline-size; }
.cv-panel *, .cv-panel *::before, .cv-panel *::after { box-sizing: border-box; }

.cv-toggle { position: relative; display: inline-flex; align-items: center; gap: 5px; border: 1px solid var(--dsw-alias-border-l2); background: var(--dsw-alias-bg-base); border-radius: 6px; padding: 3px 8px; font-size: var(--dsw-font-xxs-12-font-size, 12px); font-weight: 500; cursor: pointer; color: var(--dsw-alias-label-primary); }
.cv-toggle:hover { background: var(--dsw-alias-interactive-bg-hover-solid); }
.cv-toggle-badge { display: inline-flex; align-items: center; justify-content: center; min-width: 16px; height: 16px; padding: 0 4px; border-radius: 999px; background: var(--dsw-alias-state-error-primary, #d93025); color: #fff; font-size: 10px; font-weight: 700; line-height: 1; }

.cv-composer-trigger { border: 0; border-radius: 6px; padding: 4px 8px; background: transparent; color: var(--dsw-alias-label-secondary); font: inherit; font-size: var(--dsw-font-xxs-12-font-size, 12px); white-space: nowrap; cursor: pointer; display: inline-flex; align-items: center; gap: 4px; }
.cv-composer-trigger:hover { background: var(--dsw-alias-interactive-bg-hover-solid); color: var(--dsw-alias-label-primary); }

:where(.cv-panel, .cv-toggle, .cv-composer-trigger) :is(button, select, input, textarea, a, summary):focus-visible, .cv-toggle:focus-visible, .cv-composer-trigger:focus-visible { outline: 2px solid var(--dsw-alias-state-business-primary); outline-offset: 1px; border-radius: 4px; }

.cv-header { display: flex; align-items: center; justify-content: space-between; gap: 8px; padding: 10px 14px; border-bottom: 1px solid var(--dsw-alias-border-l2); flex-shrink: 0; }
.cv-header-left { display: flex; align-items: center; gap: 8px; min-width: 0; }
.cv-brand { font-size: 13.5px; font-weight: 700; color: var(--dsw-alias-label-primary); letter-spacing: -0.01em; }
.cv-header-actions { display: flex; align-items: center; gap: 4px; flex-shrink: 0; }

.cv-icon-btn { border: 1px solid transparent; background: transparent; color: var(--dsw-alias-label-secondary); border-radius: 6px; padding: 4px 7px; font-size: var(--dsw-font-xxs-12-font-size, 12px); cursor: pointer; display: inline-flex; align-items: center; gap: 4px; }
.cv-icon-btn:hover:not(:disabled) { background: var(--dsw-alias-interactive-bg-hover-solid); color: var(--dsw-alias-label-primary); }
.cv-icon-btn[data-active='true'] { background: var(--dsw-alias-state-business-tertiary); color: var(--dsw-alias-state-business-primary); font-weight: 600; }
.cv-icon-btn:disabled { opacity: .5; cursor: not-allowed; }

.cv-btn { border: 1px solid var(--dsw-alias-border-l2); background: var(--dsw-alias-bg-base); color: var(--dsw-alias-label-primary); border-radius: 6px; padding: 5px 10px; font-size: var(--dsw-font-xxs-12-font-size, 12px); font-weight: 500; cursor: pointer; display: inline-flex; align-items: center; justify-content: center; gap: 5px; white-space: nowrap; }
.cv-btn:hover:not(:disabled) { background: var(--dsw-alias-interactive-bg-hover-solid); }
.cv-btn:disabled { opacity: .5; cursor: not-allowed; }
.cv-btn-primary { border-color: transparent; background: var(--dsw-alias-state-business-primary); color: var(--dsw-alias-label-primary-foreground, #fff); font-weight: 600; }
.cv-btn-primary:hover:not(:disabled) { opacity: .92; background: var(--dsw-alias-state-business-primary); }
.cv-btn-danger { color: var(--dsw-alias-state-error-primary); border-color: var(--dsw-alias-border-l2); }
.cv-btn-danger:hover:not(:disabled) { background: var(--cv-error-bg); }
.cv-btn-sm { padding: 3px 8px; font-size: var(--dsw-font-xxxs-11-font-size, 11px); }

.cv-banner { display: flex; align-items: center; justify-content: space-between; gap: 8px; padding: 7px 14px; font-size: var(--dsw-font-xxs-12-font-size, 12px); border-bottom: 1px solid var(--dsw-alias-border-l1); flex-shrink: 0; }
.cv-banner-info { background: var(--dsw-alias-state-business-tertiary); color: var(--dsw-alias-state-business-primary); }
.cv-banner-error { background: var(--cv-error-bg); color: var(--dsw-alias-state-error-primary); }

.cv-body { flex: 1; overflow-y: auto; padding: 12px 14px 20px; display: flex; flex-direction: column; gap: 12px; }
.cv-group-head { display: flex; align-items: center; justify-content: space-between; font-size: var(--dsw-font-xxxs-11-font-size, 11px); font-weight: 600; color: var(--dsw-alias-label-caption); padding: 4px 2px; text-transform: uppercase; letter-spacing: 0.02em; }
.cv-group-list { display: flex; flex-direction: column; gap: 8px; }

.cv-wish-card { width: 100%; text-align: left; border: 1px solid var(--dsw-alias-border-l2); border-radius: 8px; padding: 10px 12px; background: var(--dsw-alias-bg-base); color: var(--dsw-alias-label-primary); cursor: pointer; display: flex; flex-direction: column; gap: 6px; transition: border-color 120ms ease, background 120ms ease; }
.cv-wish-card:hover { background: var(--dsw-alias-interactive-bg-hover-solid); }
.cv-wish-card[data-urgent='true'] { border-color: var(--dsw-alias-state-warn-label); background: var(--cv-warn-bg); }
.cv-wish-card-top { display: flex; align-items: flex-start; justify-content: space-between; gap: 8px; }
.cv-wish-title { font-size: 13px; font-weight: 600; line-height: 1.35; word-break: break-word; }
.cv-wish-meta { display: flex; align-items: center; flex-wrap: wrap; gap: 6px; font-size: var(--dsw-font-xxxs-11-font-size, 11px); color: var(--dsw-alias-label-secondary); }
.cv-wish-snippet { font-size: var(--dsw-font-xxs-12-font-size, 12px); color: var(--dsw-alias-label-secondary); line-height: 1.4; display: -webkit-box; -webkit-line-clamp: 2; -webkit-box-orient: vertical; overflow: hidden; }

.cv-pill { display: inline-flex; align-items: center; gap: 4px; padding: 2px 7px; border-radius: 999px; font-size: 11px; font-weight: 600; white-space: nowrap; flex-shrink: 0; }
.cv-pill-business { background: var(--dsw-alias-state-business-tertiary); color: var(--dsw-alias-state-business-primary); }
.cv-pill-warn { background: var(--cv-warn-bg); color: var(--dsw-alias-state-warn-label); }
.cv-pill-success { background: var(--cv-success-bg); color: var(--dsw-alias-state-success-primary); }
.cv-pill-error { background: var(--cv-error-bg); color: var(--dsw-alias-state-error-primary); }
.cv-pill-review { background: var(--cv-review-bg); color: var(--cv-review-primary); }
.cv-pill-muted { background: var(--cv-surface-subtle); color: var(--dsw-alias-label-secondary); }

.cv-pulse-dot { width: 6px; height: 6px; border-radius: 999px; background: currentColor; animation: cvPulse 1.3s ease-in-out infinite; }
@keyframes cvPulse { 0%, 100% { opacity: 1; transform: scale(1); } 50% { opacity: .35; transform: scale(0.75); } }

.cv-empty { border: 1px dashed var(--dsw-alias-border-l2); border-radius: 10px; padding: 24px 16px; text-align: center; display: flex; flex-direction: column; align-items: center; gap: 8px; }
.cv-empty-title { font-size: 14px; font-weight: 600; color: var(--dsw-alias-label-primary); }
.cv-empty-desc { font-size: 12px; color: var(--dsw-alias-label-secondary); line-height: 1.5; max-width: 280px; }

.cv-card { border: 1px solid var(--dsw-alias-border-l2); border-radius: 8px; padding: 12px; background: var(--dsw-alias-bg-base); display: flex; flex-direction: column; gap: 8px; }
.cv-card-highlight { border-color: var(--dsw-alias-state-warn-label); background: var(--cv-warn-bg); }
.cv-card-error { border-color: var(--dsw-alias-state-error-primary); background: var(--cv-error-bg); }
.cv-card-head { display: flex; align-items: center; justify-content: space-between; gap: 8px; }
.cv-section-title { font-size: 12.5px; font-weight: 700; color: var(--dsw-alias-label-primary); }

.cv-field { display: flex; flex-direction: column; gap: 4px; }
.cv-label { font-size: 11.5px; font-weight: 600; color: var(--dsw-alias-label-secondary); }
.cv-hint { font-size: 11px; color: var(--dsw-alias-label-caption); line-height: 1.4; }
.cv-input, .cv-select, .cv-textarea { width: 100%; border: 1px solid var(--dsw-alias-border-l2); border-radius: 6px; background: var(--dsw-alias-bg-base); color: var(--dsw-alias-label-primary); padding: 6px 8px; font-family: inherit; font-size: var(--dsw-font-xxs-12-font-size, 12px); }
.cv-textarea { resize: vertical; line-height: 1.5; }
.cv-row { display: flex; align-items: center; gap: 6px; }
.cv-row-wrap { display: flex; align-items: center; gap: 6px; flex-wrap: wrap; }

.cv-pack-grid { display: grid; grid-template-columns: 1fr; gap: 6px; }
.cv-pack-option { text-align: left; border: 1px solid var(--dsw-alias-border-l2); border-radius: 7px; padding: 8px 10px; background: var(--dsw-alias-bg-base); color: var(--dsw-alias-label-primary); cursor: pointer; display: flex; flex-direction: column; gap: 2px; }
.cv-pack-option:hover { background: var(--dsw-alias-interactive-bg-hover-solid); }
.cv-pack-option[data-selected='true'] { border-color: var(--dsw-alias-state-business-primary); background: var(--dsw-alias-state-business-tertiary); }

.cv-stepper { display: grid; grid-template-columns: repeat(5, minmax(0, 1fr)); gap: 4px; }
.cv-step { display: flex; flex-direction: column; align-items: center; gap: 4px; text-align: center; font-size: 10.5px; color: var(--dsw-alias-label-caption); }
.cv-step-bar { width: 100%; height: 4px; border-radius: 999px; background: var(--dsw-alias-border-l2); }
.cv-step[data-state='done'] { color: var(--dsw-alias-state-success-primary); font-weight: 600; }
.cv-step[data-state='done'] .cv-step-bar { background: var(--dsw-alias-state-success-primary); }
.cv-step[data-state='active'] { color: var(--dsw-alias-state-business-primary); font-weight: 700; }
.cv-step[data-state='active'] .cv-step-bar { background: var(--dsw-alias-state-business-primary); }
.cv-step[data-state='warn'] { color: var(--dsw-alias-state-warn-label); font-weight: 700; }
.cv-step[data-state='warn'] .cv-step-bar { background: var(--dsw-alias-state-warn-label); }
.cv-step[data-state='error'] { color: var(--dsw-alias-state-error-primary); font-weight: 700; }
.cv-step[data-state='error'] .cv-step-bar { background: var(--dsw-alias-state-error-primary); }

.cv-question { border: 1px solid var(--dsw-alias-border-l2); border-radius: 7px; padding: 10px; background: var(--dsw-alias-bg-base); display: flex; flex-direction: column; gap: 7px; }
.cv-question-title { font-size: 12.5px; font-weight: 600; color: var(--dsw-alias-label-primary); }
.cv-question-body { font-size: 12px; color: var(--dsw-alias-label-secondary); line-height: 1.45; }
.cv-option-list { display: flex; flex-direction: column; gap: 5px; }
.cv-option-btn { width: 100%; text-align: left; border: 1px solid var(--dsw-alias-border-l2); border-radius: 6px; padding: 7px 9px; background: var(--dsw-alias-bg-base); color: var(--dsw-alias-label-primary); font-size: 12px; cursor: pointer; display: flex; align-items: center; justify-content: space-between; gap: 8px; }
.cv-option-btn:hover { background: var(--dsw-alias-interactive-bg-hover-solid); }
.cv-option-btn[data-selected='true'] { border-color: var(--dsw-alias-state-business-primary); background: var(--dsw-alias-state-business-tertiary); font-weight: 600; }

.cv-task-list { display: flex; flex-direction: column; gap: 6px; }
.cv-task-item { border: 1px solid var(--dsw-alias-border-l1); border-radius: 6px; padding: 8px 10px; background: var(--cv-surface-subtle); display: flex; flex-direction: column; gap: 4px; }
.cv-task-head { display: flex; align-items: center; justify-content: space-between; gap: 6px; }
.cv-task-title { font-size: 12px; font-weight: 600; }
.cv-mono { font-family: ui-monospace, SFMono-Regular, Menlo, monospace; font-size: 11px; }

/* #194 global kanban: compact stacked lanes for the narrow panel. */
.cv-board { display: flex; flex-direction: column; gap: 10px; }
.cv-lane { border: 1px solid var(--dsw-alias-border-l1); border-radius: 8px; padding: 8px; background: var(--dsw-alias-bg-base); display: flex; flex-direction: column; gap: 6px; }
.cv-lane-head { display: flex; align-items: center; justify-content: space-between; font-size: 11px; font-weight: 600; color: var(--dsw-alias-label-secondary); text-transform: uppercase; letter-spacing: 0.02em; }
.cv-lane-head-attention { color: var(--dsw-alias-state-warning-primary, var(--dsw-alias-label-primary)); }
.cv-lane-head-running { color: var(--dsw-alias-state-business-primary); }
.cv-lane-head-merged { color: var(--dsw-alias-state-success-primary, var(--dsw-alias-label-primary)); }
.cv-lane-head-terminal { color: var(--dsw-alias-label-caption); }
.cv-task-card { width: 100%; text-align: left; cursor: pointer; color: var(--dsw-alias-label-primary); font: inherit; transition: border-color 120ms ease, background 120ms ease; }
.cv-task-card:hover:not(:disabled) { background: var(--dsw-alias-interactive-bg-hover-solid); }
.cv-task-card:disabled { cursor: not-allowed; opacity: 0.6; }
.cv-task-card[data-stale='true'] { opacity: 0.75; border-style: dashed; }
/* Card wrapper: process-opening button plus direct link row as siblings. */
.cv-card-process-btn { flex: 1; min-width: 0; display: flex; flex-direction: column; gap: 4px; text-align: left; background: none; border: none; padding: 0; color: var(--dsw-alias-label-primary); font: inherit; cursor: pointer; }
.cv-card-process-btn:hover .cv-task-title { color: var(--dsw-alias-state-business-primary); }
.cv-card-links { display: flex; flex-wrap: wrap; align-items: center; gap: 6px; border-top: 1px solid var(--dsw-alias-border-l1); padding-top: 5px; font-size: 11px; }
.cv-card-links a { color: var(--dsw-alias-state-business-primary); }
.cv-card-link-btn { border: 1px solid var(--dsw-alias-border-l2); border-radius: 999px; padding: 1px 8px; background: var(--dsw-alias-bg-base); color: var(--dsw-alias-label-secondary); font: inherit; font-size: 11px; cursor: pointer; }
.cv-card-link-btn:hover { color: var(--dsw-alias-label-primary); }
.cv-reply-input { width: 100%; box-sizing: border-box; border: 1px solid var(--dsw-alias-border-l2); border-radius: 6px; padding: 6px 8px; background: var(--dsw-alias-bg-base); color: var(--dsw-alias-label-primary); font: inherit; font-size: 12px; resize: vertical; }

/* Wide panel: the four explicit lanes go side by side; the ancillary
   terminal/unknown group spans the full row. Narrow panel stays stacked. */
@container (min-width: 760px) {
  .cv-board { display: grid; grid-template-columns: repeat(4, minmax(0, 1fr)); align-items: start; }
  .cv-lane-terminal { grid-column: 1 / -1; }
}

/* Long commands/paths from wave events and reconcile fallbacks must wrap
   inside the narrow process panel instead of blowing out the layout. */
.cv-process .cv-hint { overflow-wrap: anywhere; word-break: break-word; }
.cv-process .cv-mono { overflow-wrap: anywhere; }

.cv-live-console { border: 1px solid var(--dsw-alias-border-l2); border-radius: 6px; background: var(--dsw-alias-markdown-code-block, var(--cv-surface-subtle)); padding: 8px 10px; max-height: 220px; overflow-y: auto; font-family: ui-monospace, SFMono-Regular, Menlo, monospace; font-size: 11.5px; line-height: 1.5; display: flex; flex-direction: column; gap: 4px; }
.cv-log-status { color: var(--dsw-alias-state-business-primary); font-weight: 600; }
.cv-log-tool { color: var(--cv-review-primary); }
.cv-log-thought { color: var(--dsw-alias-label-caption); white-space: pre-wrap; }
.cv-log-text { color: var(--dsw-alias-label-primary); white-space: pre-wrap; word-break: break-word; }

.cv-details summary { cursor: pointer; font-size: 12px; font-weight: 600; color: var(--dsw-alias-label-secondary); user-select: none; }
.cv-details[open] summary { margin-bottom: 6px; color: var(--dsw-alias-label-primary); }

.cv-ul { margin: 0; padding-left: 16px; display: flex; flex-direction: column; gap: 3px; font-size: 12px; color: var(--dsw-alias-label-secondary); }
.cv-finding { border-left: 3px solid var(--dsw-alias-border-l2); padding: 5px 8px; background: var(--cv-surface-subtle); border-radius: 0 5px 5px 0; font-size: 12px; display: flex; flex-direction: column; gap: 3px; }
.cv-finding[data-severity='CRITICAL'] { border-left-color: var(--dsw-alias-state-error-primary); }
.cv-finding[data-severity='WARNING'] { border-left-color: var(--dsw-alias-state-warn-label); }
.cv-finding[data-severity='INFORMATIONAL'] { border-left-color: var(--dsw-alias-state-business-primary); }

.cv-role-grid { display: grid; grid-template-columns: 1fr 1fr; gap: 6px; }
@container (max-width: 340px) { .cv-role-grid { grid-template-columns: 1fr; } }

.cv-scope-bar { display: flex; flex-direction: column; gap: 8px; padding-bottom: 8px; border-bottom: 1px solid var(--dsw-alias-border-l1); }
.cv-segmented { display: grid; grid-template-columns: 1fr 1fr; gap: 2px; padding: 2px; border-radius: 7px; background: var(--cv-surface-subtle); border: 1px solid var(--dsw-alias-border-l1); }
.cv-seg-btn { border: none; border-radius: 5px; padding: 5px 8px; background: transparent; color: var(--dsw-alias-label-secondary); font-size: 12px; font-weight: 500; cursor: pointer; display: inline-flex; align-items: center; justify-content: center; gap: 5px; }
.cv-seg-btn[data-active='true'] { background: var(--dsw-alias-bg-base); color: var(--dsw-alias-label-primary); font-weight: 600; box-shadow: 0 1px 2px rgba(0, 0, 0, 0.06); }
.cv-seg-count { padding: 0 5px; border-radius: 999px; font-size: 10px; font-weight: 700; background: var(--dsw-alias-state-business-tertiary); color: var(--dsw-alias-state-business-primary); }
.cv-ws-context { display: flex; flex-direction: column; gap: 5px; }
.cv-ws-name { flex: 1; font-size: 13px; font-weight: 600; color: var(--dsw-alias-label-primary); overflow: hidden; text-overflow: ellipsis; white-space: nowrap; }
.cv-filter-bar { display: flex; align-items: center; justify-content: space-between; gap: 6px; flex-wrap: wrap; }
.cv-filter-pill { border: 1px solid var(--dsw-alias-border-l2); background: var(--dsw-alias-bg-base); color: var(--dsw-alias-label-secondary); border-radius: 999px; padding: 3px 8px; font-size: 11px; cursor: pointer; }
.cv-filter-pill[data-active='true'] { border-color: var(--dsw-alias-state-business-primary); background: var(--dsw-alias-state-business-tertiary); color: var(--dsw-alias-state-business-primary); font-weight: 600; }
.cv-select-compact { width: auto; padding: 3px 6px; font-size: 11px; }
.cv-tag { display: inline-flex; align-items: center; padding: 1px 6px; border-radius: 4px; font-size: 10.5px; background: var(--cv-surface-subtle); color: var(--dsw-alias-label-secondary); border: 1px solid var(--dsw-alias-border-l1); }
.cv-gh-num { color: var(--dsw-alias-label-caption); font-weight: 600; }
.cv-gh-link { color: var(--dsw-alias-state-business-primary); text-decoration: none; font-weight: 600; }
.cv-gh-link:hover { text-decoration: underline; }
`

export function installStyles(): () => void {
  const id = `cv-styles-${PANEL_ID}`
  if (document.getElementById(id)) return () => {}
  const style = document.createElement('style')
  style.id = id
  style.textContent = PANEL_CSS
  document.head.appendChild(style)
  return () => style.remove()
}
