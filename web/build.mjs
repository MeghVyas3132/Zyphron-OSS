// Builds the pages' CSS, JavaScript, icons and fonts into
// internal/server/web/static, which is committed: building Zyphron needs no Node.
import { build } from 'esbuild'
import { execFileSync } from 'node:child_process'
import { copyFileSync, mkdirSync, readFileSync, readdirSync, rmSync, writeFileSync } from 'node:fs'

const out = '../internal/server/web/static'
rmSync(out, { recursive: true, force: true })
mkdirSync(`${out}/fonts`, { recursive: true })

// Basecoat's nova style is one file with a commented section per component;
// only the components the templates use are kept.
const used = { Button: 'button', Textarea: 'textarea', Input: 'input', 'Native Select': 'native-select', Dialog: 'dialog',
  Checkbox: 'checkbox', Switch: 'switch', Field: 'field', Label: 'label', Table: 'table', Toast: 'toast' }
const nova = readFileSync('node_modules/basecoat-css/dist/styles/nova.css', 'utf8')
const section = (name) => {
  const from = nova.indexOf(`\n  /* ${name} */\n`)
  if (from < 0) throw new Error(`basecoat has no section ${name} any more`)
  const to = nova.slice(from + 5).search(/\n  \/\* [A-Z][A-Za-z ]* \*\/\n|\n}\s*$/)
  return nova.slice(from, from + 5 + to)
}
const dist = '../node_modules/basecoat-css/dist'
mkdirSync('.build', { recursive: true })
writeFileSync('.build/basecoat.css', `@import '${dist}/base/base.css';
${Object.values(used).map((f) => `@import '${dist}/components/${f}.css';`).join('\n')}
@layer components {${Object.keys(used).map(section).join('\n')}\n}
`)

for (const css of ['app', 'public'])
  execFileSync('node_modules/.bin/tailwindcss', ['-i', `src/${css}.css`, '-o', `${out}/${css}.css`, '--minify'], { stdio: ['ignore', 'ignore', 'inherit'] })

await build({
  entryPoints: ['src/app.js', 'src/login.js', 'src/landing.js', 'src/theme.js'],
  bundle: true, minify: true, format: 'iife', target: 'es2022', outdir: out, legalComments: 'none',
})

const fonts = { 'national-park': 'national-park', 'atkinson-hyperlegible-next': 'atkinson', 'atkinson-hyperlegible-mono': 'atkinson-mono' }
for (const [pkg, name] of Object.entries(fonts))
  copyFileSync(`node_modules/@fontsource-variable/${pkg}/files/${pkg}-latin-wght-normal.woff2`, `${out}/fonts/${name}.woff2`)
copyFileSync('src/favicon.svg', `${out}/favicon.svg`)

// The icons the templates name, as one sprite.
const names = new Set()
for (const f of readdirSync('../internal/server/web/templates'))
  for (const m of readFileSync(`../internal/server/web/templates/${f}`, 'utf8').matchAll(/\{\{icon "([a-z0-9-]+)"\}\}/g)) names.add(m[1])
const symbols = [...names].sort().map((n) => {
  const svg = readFileSync(`node_modules/lucide-static/icons/${n}.svg`, 'utf8')
  return `<symbol id="${n}" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2" stroke-linecap="round" stroke-linejoin="round">${svg.replace(/[\s\S]*?<svg[\s\S]*?>|<\/svg>/g, '').replace(/\s+/g, ' ').trim()}</symbol>`
})
writeFileSync(`${out}/icons.svg`, `<svg xmlns="http://www.w3.org/2000/svg">${symbols.join('')}</svg>\n`)

// The licences of what is served.
const parts = { 'htmx.org': 'LICENSE', idiomorph: 'LICENSE', 'basecoat-css': 'LICENSE.md', tailwindcss: 'LICENSE', 'lucide-static': 'LICENSE',
  '@fontsource-variable/national-park': 'LICENSE', '@fontsource-variable/atkinson-hyperlegible-next': 'LICENSE', '@fontsource-variable/atkinson-hyperlegible-mono': 'LICENSE' }
writeFileSync(`${out}/LICENSES.txt`, Object.entries(parts).map(([p, f]) =>
  `${p} ${JSON.parse(readFileSync(`node_modules/${p}/package.json`)).version}\n\n${readFileSync(`node_modules/${p}/${f}`, 'utf8').trim()}\n`).join(`\n${'-'.repeat(72)}\n\n`))
