import { defineConfig } from 'vite';

export default defineConfig({
  publicDir: false,
  define: { 'process.env.NODE_ENV': JSON.stringify('production') },
  esbuild: { jsx: 'automatic' },
  build: {
    lib: { entry: 'src/main.tsx', name: 'EioPanel', formats: ['iife'], fileName: () => 'admin.js', cssFileName: 'panel' },
    cssCodeSplit: false,
    cssMinify: 'esbuild',
    target: 'es2020'
  }
});
