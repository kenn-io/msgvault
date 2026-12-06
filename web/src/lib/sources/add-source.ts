interface SourceKind {
  id: string;
  name: string;
  description: string;
}

export interface CommandSourceKind extends SourceKind {
  docs: string;
}

export type AddSourceKind = CommandSourceKind | (SourceKind & { settings: 'carddav' });

export const ADD_SOURCE_KINDS: readonly AddSourceKind[] = [
  {
    id: 'gmail', name: 'Gmail', description: 'Includes Google Workspace',
    docs: 'https://msgvault.io/docs/setup/#configure-oauth',
  },
  {
    id: 'microsoft', name: 'Microsoft', description: 'Outlook.com, Hotmail, or Microsoft 365',
    docs: 'https://msgvault.io/docs/guides/oauth-setup/#microsoft-365-outlook-hotmail',
  },
  {
    id: 'imap', name: 'IMAP mailbox', description: 'Any other mail provider',
    docs: 'https://msgvault.io/docs/setup/#add-an-imap-account',
  },
  {
    id: 'contacts', name: 'Contacts', description: 'Google, Microsoft, or CardDAV address books',
    settings: 'carddav',
  },
];

export interface IMAPPreset {
  id: string;
  name: string;
  host: string;
  /** The provider's page for creating the app password its IMAP access needs. */
  appPasswords: string;
}

/** Providers from the setup guide's IMAP server table; each uses SSL/TLS on port 993. */
export const IMAP_PRESETS: readonly IMAPPreset[] = [
  { id: 'fastmail', name: 'Fastmail', host: 'imap.fastmail.com', appPasswords: 'https://www.fastmail.help/hc/en-us/articles/360058752854' },
  { id: 'icloud', name: 'iCloud', host: 'imap.mail.me.com', appPasswords: 'https://support.apple.com/en-us/102654' },
  { id: 'yahoo', name: 'Yahoo', host: 'imap.mail.yahoo.com', appPasswords: 'https://help.yahoo.com/kb/SLN15241.html' },
];

/** What a person pastes into a coding agent to have it set msgvault up. */
export const AGENT_SETUP_PROMPT = 'Help me set up msgvault on this computer. Read https://msgvault.io/llms.txt and https://msgvault.io/docs/guides/sources/, run `msgvault list-accounts --json` to see which accounts are connected and `msgvault setup status --json` to see optional features, help me connect Gmail, IMAP, or import an archive, and run `msgvault agent setup` so you can search my archive.';
