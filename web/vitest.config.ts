import { defineConfig, mergeConfig } from 'vitest/config'
import viteConfig from './vite.config'

// Component tests run in jsdom against web/src directly, with no Go server.
// The Vite config (plugins, the @ alias) is shared so the two can't drift.
export default mergeConfig(
  viteConfig,
  defineConfig({
    test: {
      environment: 'jsdom',
      include: ['src/**/*.test.{ts,tsx}'],
      setupFiles: ['src/test-setup.ts'],
      restoreMocks: true,
    },
  }),
)
