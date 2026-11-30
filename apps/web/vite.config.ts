import { defineConfig } from 'vitest/config';
import react from '@vitejs/plugin-react';
export default defineConfig({
  plugins:[react()],
  server:{
    port:5173,
    proxy:{'/api':'http://localhost:8081'},
    fs:{allow:['.', '../bff/src/core']},
    headers:{'Cache-Control':'no-store', 'Referrer-Policy':'no-referrer'},
  },
  test:{environment:'jsdom', setupFiles:['test/setup.ts']},
});
