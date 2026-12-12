import fs from 'node:fs'
import path from 'node:path'
import { defineConfig } from 'vite'
import react from '@vitejs/plugin-react'
import tailwindcss from '@tailwindcss/vite'

function preserveGitkeep() {
  return {
    name: 'preserve-dist-gitkeep',
    closeBundle() {
      const distDir = path.resolve(__dirname, 'dist')
      fs.mkdirSync(distDir, { recursive: true })
      fs.writeFileSync(path.join(distDir, '.gitkeep'), '')
    },
  }
}

export default defineConfig({
  base: './',
  plugins: [react(), tailwindcss(), preserveGitkeep()],
  server: {
    port: 5173,
    proxy: {
      '/api': 'http://127.0.0.1:8080',
      '/health': 'http://127.0.0.1:8080',
    },
  },
  build: {
    outDir: 'dist',
    emptyOutDir: true,
    sourcemap: false,
  },
})
