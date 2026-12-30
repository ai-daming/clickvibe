// Vite raw-import declaration: lets tests load a real stylesheet's source
// (e.g. theme-rpg.css) into a jsdom <style> element.
declare module '*.css?raw' {
  const css: string
  export default css
}
