/** The sections of the Settings page. */
export type SettingsTab = 'general' | 'models' | 'providers' | 'mcp' | 'skills' | 'app' | 'about';
export const SETTINGS_TABS: { id: SettingsTab; label: string; hint?: string }[] = [
  { id: 'general', label: 'General', hint: 'How much work runs at once, how agents talk, and where new projects go.' },
  { id: 'models', label: 'Models & cost' },
  { id: 'providers', label: 'Providers & limits', hint: 'The Codex and Claude CLIs on this computer, and what happens when one runs out.' },
  { id: 'mcp', label: 'MCP servers' },
  { id: 'skills', label: 'Skills', hint: 'What the Shop knows, and where each skill came from.' },
  { id: 'app', label: 'App & storage', hint: 'How the app runs on this computer, and the disk it may use.' },
  { id: 'about', label: 'About', hint: 'Which build is running, and whether a newer release is out.' },
];
export const TAB_KEY = 'slop-machine.settingsTab';
/** The tab to open: MCP after an MCP sign-in returns to /#settings, otherwise the last one used. */
export function initialSettingsTab(hash: string, remembered: string | null): SettingsTab {
  if (hash === '#settings') return 'mcp';
  return SETTINGS_TABS.some(t => t.id === remembered) ? remembered as SettingsTab : 'general';
}

