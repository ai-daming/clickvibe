export const MOBILE_BREAKPOINT = 768
export const DEFAULT_PANEL_RATIO = 0.28
export const PANEL_MIN = 320

export function resolveDesktopPanelWidth(viewportWidth: number, preferredWidth?: number): number {
  const viewport = Math.max(0, Math.round(viewportWidth))
  const upper = Math.max(PANEL_MIN, Math.round(viewport * 0.7))
  const requested = preferredWidth ?? viewport * DEFAULT_PANEL_RATIO
  return Math.round(Math.min(upper, Math.max(PANEL_MIN, requested)))
}

export function resolvePanelLayout(
  viewportWidth: number,
  preferredWidth?: number,
): { mobile: boolean; panelWidth: number; pushWidth: number } {
  if (viewportWidth < MOBILE_BREAKPOINT) {
    return {
      mobile: true,
      panelWidth: Math.max(0, Math.round(viewportWidth)),
      pushWidth: 0,
    }
  }
  const panelWidth = resolveDesktopPanelWidth(viewportWidth, preferredWidth)
  return {
    mobile: false,
    panelWidth,
    pushWidth: panelWidth,
  }
}
