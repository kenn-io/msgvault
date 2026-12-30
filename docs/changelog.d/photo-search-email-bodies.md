### Bug fixes

- Photo search now finds photos in the body of an email, including mail you already archived. It skips GIFs, images under 240 pixels on the shorter side, and downloaded remote images. Local photo search adds the photos on its next run. Hosted providers keep indexing attachments. To include body photos, run `msgvault multimodal build --yes` or select **Build visual index** in the web app. For mail imported before v0.20.0, run `msgvault repair-attachment-roles` first. Photos whose role it can't determine stay out of photo search.
