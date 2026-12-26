// Every script of the page parses as a module, and every name one imports is
// one the other gives. A slip here leaves the whole page blank, and the other
// tests load only some of the modules.
import test from 'node:test';
import assert from 'node:assert/strict';
import { readdirSync, readFileSync } from 'node:fs';
import { spawnSync } from 'node:child_process';
import path from 'node:path';

const root = path.join(import.meta.dirname, '../static');
const files = ['app.js', ...readdirSync(path.join(root, 'js')).filter((f) => f.endsWith('.js')).map((f) => 'js/' + f)];
const text = new Map(files.map((f) => [f, readFileSync(path.join(root, f), 'utf8')]));

test('every script parses as a module', () => {
  assert.ok(files.length > 25);
  for (const f of files) {
    const r = spawnSync(process.execPath, ['--input-type=module', '--check', '-'], { input: text.get(f), encoding: 'utf8' });
    assert.equal(r.status, 0, `${f}: ${r.stderr.slice(0, 400)}`);
  }
});

test('every imported name is exported where it is imported from', () => {
  const gives = (src) => new Set([
    ...[...src.matchAll(/^export (?:async )?(?:function\*?|const|let|class) ([\w$]+)/gm)].map((m) => m[1]),
    ...[...src.matchAll(/^export (?:const|let) \{([^}]*)\}/gm), ...src.matchAll(/^export \{([^}]*)\}/gm)].flatMap((m) => m[1].split(',').map((x) => x.trim().split(/\s+as\s+|:\s*/).pop())),
    ...[...src.matchAll(/^export (?:const|let) (.*);$/gm)].flatMap((m) => [...m[1].matchAll(/(?:^|, )([\w$]+) = /g)].map((x) => x[1]))]);
  for (const [f, src] of text) {
    for (const m of src.matchAll(/^import \{([^}]*)\} from '(\.[^']+)'/gm)) {
      const to = path.posix.normalize(path.posix.join(path.posix.dirname(f), m[2]));
      assert.ok(text.has(to), `${f} imports ${to}, which is not there`);
      const has = gives(text.get(to));
      for (const n of m[1].split(',').map((x) => x.trim().split(/\s+as\s+/)[0]).filter(Boolean)) assert.ok(has.has(n), `${f} imports ${n} from ${to}, which does not give it`);
    }
  }
});
