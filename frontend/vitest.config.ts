import { defineConfig } from 'vitest/config';

// Unit tests for pure logic only (no DOM). User journeys are covered by tests/ui (Playwright).
// `npm run test:coverage` writes coverage/lcov.info for SonarQube (sonar.javascript.lcov.reportPaths).
export default defineConfig({
  test: {
    include: ['src/**/*.test.ts'],
    environment: 'node',
    coverage: {
      provider: 'v8',
      // projectRoot '..' makes lcov paths repo-relative (frontend/src/...), as SonarQube resolves them.
      reporter: ['text-summary', ['lcov', { projectRoot: '..' }]],
      reportsDirectory: 'coverage',
      include: ['src/**/*.{ts,tsx}'],
      exclude: ['src/**/*.test.ts', 'src/wailsjs/**', 'src/services/devMock.ts', 'src/**/*.d.ts'],
    },
  },
});
