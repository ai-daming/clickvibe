/** @type {import('tailwindcss').Config} */
export default {
  content: ['./index.html', './src/**/*.{ts,tsx}'],
  theme: {
    extend: {
      colors: {
        // Semantic theme variables: views reference these, the values live
        // in index.css so retheming never touches component code.
        surface: 'var(--cv-surface)',
        surfaceRaised: 'var(--cv-surface-raised)',
        ink: 'var(--cv-ink)',
        inkMuted: 'var(--cv-ink-muted)',
        line: 'var(--cv-line)',
        accent: 'var(--cv-accent)',
        accentSoft: 'var(--cv-accent-soft)',
        danger: 'var(--cv-danger)',
        ok: 'var(--cv-ok)',
      },
    },
  },
  plugins: [],
}
