/// <reference types="vite/client" />

interface ImportMetaEnv {
  readonly VITE_ESM_MOCK?: string;
}

declare module "*.yaml?raw" {
  const src: string;
  export default src;
}
