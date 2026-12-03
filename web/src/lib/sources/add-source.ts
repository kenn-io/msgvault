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
