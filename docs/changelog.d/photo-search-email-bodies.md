### Bug fixes

- Photo search now finds photos in the body of an email, including mail you already archived. It skips GIFs, images under 240 pixels on the shorter side, and downloaded remote images. Local photo search adds the photos on its next run. If you use a hosted provider, run `msgvault multimodal build --yes` or select **Build visual index** in the web app; until then, search uses the existing index and no new attachments are indexed.
