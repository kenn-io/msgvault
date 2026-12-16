const baseURL = process.env.MSGVAULT_DOCS_BASE_URL;
if (!baseURL) throw new Error('MSGVAULT_DOCS_BASE_URL is required');

const config = {
  testDir: '../../web/tests',
  workers: 1,
  timeout: process.env.CI ? 60_000 : 45_000,
  reporter: [['list']],
  use: {
    baseURL,
    viewport: { width: 1920, height: 1080 },
    locale: 'en-US',
    timezoneId: 'UTC',
    contextOptions: { reducedMotion: 'reduce' },
    // Single-threaded software rasterization without partial raster avoids
    // GPU/SwiftShader +/-1 subpixel rounding variance on rounded borders.
    launchOptions: {
      args: [
        '--disable-gpu',
        '--disable-gpu-compositing',
        '--disable-partial-raster',
        '--num-raster-threads=1'
      ]
    },
    trace: 'retain-on-failure',
    screenshot: 'only-on-failure',
    video: 'retain-on-failure'
  }
};

export default config;
