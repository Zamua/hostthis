// The modules the build supplies (build/*.mjs) and the vendored WebAssembly.

declare module "hostthis:build" {
  export const BUILD: string;
}

declare module "hostthis:shells" {
  export interface Shell {
    version: string;
    csp?: string;
    assets: Record<string, string>;
  }
  export const table: { csp: Record<string, string>; kinds: Record<string, { shell: string; raw: string }>; shells: Record<string, Shell> };
  export const templates: Record<string, string>;
  export const r2: string[];
}

declare module "*.wasm" {
  const module: WebAssembly.Module;
  export default module;
}
