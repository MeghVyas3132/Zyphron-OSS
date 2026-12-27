// Runs before the page paints: dark follows the system.
const dark = matchMedia('(prefers-color-scheme: dark)')
const apply = () => document.documentElement.classList.toggle('dark', dark.matches)
dark.addEventListener('change', apply)
apply()
