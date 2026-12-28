import { defineConfig } from 'vite'

// One script and one stylesheet for control-pane's widgets/ and assets/, committed in ../panel:
// the box builds nothing. The page's CSP allows no other host, so SVAR's web fonts are left out.
export default defineConfig({
  define: { 'process.env.NODE_ENV': '"production"' },
  plugins: [{ name: 'no-remote-fonts', enforce: 'pre', transform: (code, id) => id.includes('@svar-ui') && id.endsWith('.css') ? code.replace(/@font-face\s*\{[^}]*\}/g, '') : null }],
  build: {
    outDir: '../panel', emptyOutDir: false, copyPublicDir: false,
    lib: { entry: 'src/board.tsx', formats: ['iife'], name: 'ztaskBoard', fileName: () => 'widgets/ztask-board.js', cssFileName: 'assets/ztask-board' },
  },
})
