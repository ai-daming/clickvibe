// Vite asset module declarations for the poster's static artwork. The web
// app does not enable vite/client types, so imported binaries need explicit
// declarations to type-check.
declare module '*.webp' {
  const src: string
  export default src
}
