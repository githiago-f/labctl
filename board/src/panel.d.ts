// what control-pane gives a widget (its README, "Your own widgets")
interface PanelCtx {
  toast(text: string, bad?: boolean): void
  confirm(title: string, text: string, label: string, typed?: string, danger?: boolean): Promise<boolean>
  refresh(sources: string[]): void
  onDestroy(f: () => void): void
}
declare const panel: {
  widget(type: string, make: (node: HTMLElement, cfg: Record<string, unknown>, ctx: PanelCtx) => { update(data: unknown): void }): void
  api(path: string, body?: unknown): Promise<{ data: unknown }>
}
declare module '@svar-ui/kanban-locales'
declare module '@svar-ui/core-locales'
