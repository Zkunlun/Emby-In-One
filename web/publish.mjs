import { copyFile, readdir } from 'node:fs/promises';

const url = path => new URL(path, import.meta.url);
const files = await readdir(url('./dist/'));
if (files.sort().join(',') !== 'admin.js,panel.css') {
  throw new Error('Expected exactly one JS bundle and one stylesheet in dist/');
}
for (const [source, target] of [
  ['dist/admin.js', 'admin.js'],
  ['dist/panel.css', 'vendor/panel.css'],
  ['admin.html', 'admin.html'],
  ['favicon.svg', 'vendor/favicon.svg']
]) {
  await copyFile(url(source), url('../public/' + target));
}
