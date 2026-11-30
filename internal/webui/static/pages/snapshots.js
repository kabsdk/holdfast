import { html, useState, useEffect, useRef, useMemo, usePoll, useAction, link, fmtTime, fmtDay, cmpTime, bytes, can, ErrorBox, Loading, Menu, isPG, dbIcon, dumpFile, folderIcon, SiteTag, browserZone } from '../lib.js';
import { DateField, rangeProblem } from '../datefield.js';
import { api } from '../api.js';
import { Restore, PGRestore, DeleteDialog, EVERYTHING, onlyThis } from './restore.js';
import { point, copiesByOriginal, WORD_A, WORD_B } from '../keep.js';

// fate is what happens to a snapshot, in a word or two: kept and why, waiting to be deleted, or gone.
export function fate(s) {
  const why = (s.deletion_requested_by ? ` as ${s.deletion_requested_by} asked` : '') + (s.deletion_reason ? ` (“${s.deletion_reason}”)` : '');
  if (s.gone_at && s.deleted_by_holdfast) return { kind: '', text: `deleted by Holdfast ${fmtTime(s.gone_at)}${why}` + (s.really_gone_by ? `; S3's old versions expire by ${fmtDay(s.really_gone_by)}` : '; its data is freed at the next prune') };
  if (s.gone_at) return { kind: 'error', text: `gone from the repository ${fmtTime(s.gone_at)}, without Holdfast deleting it` };
  if (s.deletion_requested_at) return { kind: 'warning', text: `deletion asked ${fmtTime(s.deletion_requested_at)}; it waits 7 days` };
  if (s.deleted_in_primary_at) return { kind: 'warning', text: `deleted in primary ${fmtTime(s.deleted_in_primary_at)}: an admin there deleted the original. This copy stays unless you delete it here too` };
  if (s.pending_until) return { kind: 'warning', text: `outside the new retention; pending until ${fmtTime(s.pending_until)}` };
  if (s.kept_by && s.kept_by.length) return { kind: 'ok', text: 'kept: ' + s.kept_by.join(', ') };
  if (!s.made_by_holdfast) return { kind: 'warning', text: 'not made by Holdfast; left alone' };
  return { kind: '', text: '' };
}

// FindHelp is the search box's ?: what can be typed, on hover, or on focus from the keyboard.
function FindHelp() {
  return html`<span class="help" tabindex="0" aria-label="What you can search for">?<span class="helppop" role="tooltip">
    <p>Looks for files and folders by name, as <code>restic find</code> does: on a job's page in all its snapshots, on a snapshot's page in that one. Names and metadata only, never contents.</p>
    <table><tbody>
      <tr><td>nginx.conf</td><td>that exact name</td></tr>
      <tr><td>*.yaml</td><td><code>*</code> is any text: every name ending in .yaml</td></tr>
      <tr><td>app-?.log</td><td><code>?</code> is one character: app-1.log, app-2.log…</td></tr>
      <tr><td>report[12].pdf</td><td><code>[12]</code> is one of 1 or 2</td></tr>
      <tr><td>config/*.yaml</td><td>with a <code>/</code>, the end of a path: .yaml files in a folder named config</td></tr>
      <tr><td>**/secrets.yaml</td><td><code>**</code> is any number of folders</td></tr>
    </tbody></table>
    <p style="margin:0">Upper and lower case differ unless <b>Ignore case</b> is on, under Options. Regular expressions don't work: restic has none.</p></span></span>`;
}

// FindBox is the one search box of a job's page and a snapshot's (spec §5.2): a name or a pattern, its ?, Find, and
// under Options restic find's own: Ignore case, and the days files were modified, in Holdfast's date field. A wrong
// day turns its field red, says why, and turns Find off; the server checks the same, in the same words. onFind gets
// the query; what it finds is the caller's to show, under the box.
export function FindBox({ title, placeholder, busy, onFind, onClear, cls, children, changes }) {
  const [text, setText] = useState('');
  const [opts, setOpts] = useState(false);
  const [ic, setIc] = useState(false);
  const [from, setFrom] = useState('');
  const [to, setTo] = useState('');
  const [show, setShow] = useState('');
  const dated = !(changes && show); // the days are for the snapshots that hold it
  const range = dated ? rangeProblem(from, to) : { msg: '', bad: {} };
  const set = [ic, changes && show, dated && from.trim(), dated && to.trim()].filter(Boolean).length;
  const go = (e) => {
    e.preventDefault();
    if (text.trim().length < 2 || range.msg) return;
    const f = dated ? from.trim() : '', t = dated ? to.trim() : '';
    onFind({ pattern: text.trim(), ignore_case: ic || undefined, oldest: f || undefined, newest: t || undefined, tz: f || t ? browserZone() : undefined, only: (changes && show) || undefined }, text.trim());
  };
  return html`<div class=${'panel findfile' + (cls ? ' ' + cls : '')}>
    <form class="row" style="align-items:center" onSubmit=${go}>
      <b style="white-space:nowrap">${title}</b>
      <input aria-label="A name or a pattern" placeholder=${placeholder} value=${text} onInput=${(e) => { setText(e.target.value); if (!e.target.value) onClear?.(); }} style="flex:1;min-width:14rem" />
      <${FindHelp} />
      <button disabled=${busy || !!range.msg} title=${range.msg ? 'Correct the dates first' : ''}>Find</button>
      <button type="button" class="link" aria-expanded=${opts ? 'true' : 'false'} onClick=${() => setOpts(!opts)}>Options${set && !opts ? ` (${set})` : ''} ${opts ? '▴' : '▾'}</button>
    </form>
    ${opts && html`<div class="findopts">
      <label style="display:inline-flex;gap:.35rem;align-items:center"><input type="checkbox" checked=${ic} onChange=${(e) => setIc(e.target.checked)} /> Ignore case</label>
      ${changes && html`<label style="display:inline-flex;gap:.4rem;align-items:center">Show <select value=${show} onChange=${(e) => setShow(e.target.value)}>
        <option value="">snapshots that hold it</option><option value="added">where it was added</option><option value="removed">where it was removed</option></select></label>`}
      ${dated && html`<span style="display:inline-flex;gap:.4rem;align-items:center;flex-wrap:wrap">Modified from
        <${DateField} label="Modified from" value=${from} onChange=${setFrom} max=${range.bad.to ? '' : to.trim()} maxWhy="after To" bad=${range.bad.from} />
        to <${DateField} label="Modified to" value=${to} onChange=${setTo} min=${range.bad.from ? '' : from.trim()} minWhy="before From" bad=${range.bad.to} /></span>`}
      ${range.msg && html`<span class="datemsg errtext small-text" role="alert">${range.msg}</span>`}
    </div>`}
    ${children}
  </div>`;
}

// FindFile is the search box at the top of a job's page, over all the agent's snapshots, showing the job's matches.
export function FindFile({ fqdn, job }) {
  const [text, setText] = useState('');
  const [mode, setMode] = useState(''); // '', added or removed: what the find was asked to show
  const act = useAction();
  const found = (act.done || []).filter((f) => !job || f.job_id === job);
  // A snapshot's folder; with a change, shown alone against the snapshot the find compared it with.
  const at = (id, p, only, against) => link('agents', fqdn, 'snapshots', id) + '/files?path=' + encodeURIComponent(p.slice(0, p.lastIndexOf('/')) || '/')
    + (only ? '&only=' + only : '') + (against ? '&against=' + against : '');
  return html`<${FindBox} title="Find a file" placeholder="A name or pattern in any snapshot, e.g. nginx.conf or *.yaml" busy=${act.busy} changes=${true}
      onFind=${(query, t) => { setText(t); setMode(query.only || ''); act.run(() => api.find(fqdn, query)); }} onClear=${() => act.reset()}>
    <${ErrorBox} error=${act.error} />
    ${act.busy && html`<${Loading} what="every snapshot" />`}
    ${act.done && (found.length === 0 ? html`<p class="muted">${mode ? `No file matching “${text}” was ${mode} in any snapshot${job ? ' of this job' : ''}.` : `No file matching “${text}” in any snapshot${job ? ' of this job' : ''}.`}</p>`
      : mode ? html`<table class="found">
      <thead><tr><th>Path</th><th>${mode === 'removed' ? 'Removed in' : 'Added in'}</th>${mode === 'removed' && html`<th>Last in</th>`}<th>Size</th><th>Owner · mode</th><th>Modified</th></tr></thead>
      <tbody>${found.flatMap((f) => f.matches.map((m) => html`<tr>
        <td class="mono">${m.path}</td>
        <td><a class="mono" href=${at(f.snapshot, m.path, f.against ? mode : '', f.against)}>${f.short_id}</a> · ${fmtTime(f.time)}${f.first_backup ? html` <span class="muted" data-tip="The job's first snapshot: it was in the first backup">· first backup</span>`
          : f.older_gone ? html` <span class="muted" data-tip="Older snapshots of this job are deleted: it was added then or before">· oldest kept</span>` : ''}</td>
        ${mode === 'removed' && html`<td><a class="mono" href=${at(f.against, m.path)}>${f.against_short_id}</a> · ${fmtTime(f.against_time)}</td>`}
        <td>${bytes(m.size)}</td><td>${m.user || m.uid} · ${m.permissions}</td><td>${fmtTime(m.mtime)}</td>
      </tr>`))}</tbody></table>`
      : html`<table class="found">
      <thead><tr><th>Path</th><th>Snapshot</th><th>Size</th><th>Owner · mode</th><th>Modified</th></tr></thead>
      <tbody>${found.flatMap((f) => f.matches.map((m) => html`<tr>
        <td class="mono">${m.path}</td>
        <td><a class="mono" href=${link('agents', fqdn, 'snapshots', f.snapshot) + '/files?path=' + encodeURIComponent(m.path.slice(0, m.path.lastIndexOf('/')) || '/')}>${f.short_id}</a> · ${fmtTime(f.time)}</td>
        <td>${bytes(m.size)}</td><td>${m.user || m.uid} · ${m.permissions}</td><td>${fmtTime(m.mtime)}</td>
      </tr>`))}</tbody></table>`)}
  <//>`;
}

/* ---------------- one snapshot ---------------- */

// A files snapshot is one tree (round 10): its folders open in place, each entry with what changed against an older
// snapshot of the job, as restic diff marks it, and its mode, owner, size and time. A folder is read when it is opened
// (restic ls of that folder, 1 000 entries at a time); the marks come from one restic diff. Names and metadata only:
// Holdfast never shows a file's contents.
const CHANGE = {
  '+': ['add', '+ new', 'in this snapshot, not in the older one'],
  '-': ['del', '− removed', 'in the older snapshot, not in this one'],
  M: ['mod', 'M changed', 'its content changed'],
  U: ['meta', 'U metadata', 'only its metadata changed: mode, owner or times'],
  T: ['type', 'T type', 'its type changed, such as a file that is a symlink now'],
};
// What the API calls each mark, in a count and in ?only=; and what clicking its count shows.
const ONLY = { '+': 'added', '-': 'removed', M: 'content_changed', U: 'metadata_changed', T: 'type_changed' };
const MARK_OF = Object.fromEntries(Object.entries(ONLY).map(([m, w]) => [w, m]));
const WHAT = { '+': 'the new files', '-': 'the removed files', M: 'the files whose content changed',
  U: 'the files whose metadata alone changed', T: 'the files whose type changed' };
const MAX_CHANGE_PAGES = 10; // the first 10 000 changes mark the tree
const trimSlash = (p) => (p.length > 1 && p.endsWith('/') ? p.slice(0, -1) : p);
const parentOf = (p) => p.slice(0, p.lastIndexOf('/')) || '/';
const childOf = (dir, name) => (dir === '/' ? '/' + name : dir + '/' + name);

// loadChanges reads restic diff's marks against an older snapshot, a page of 1 000 at a time.
async function loadChanges(fqdn, id, against, only) {
  const first = await api.changes(fqdn, id, against, 1, only);
  let all = first.changes;
  for (let p = 2; p <= Math.min(first.pages, MAX_CHANGE_PAGES); p++) all = all.concat((await api.changes(fqdn, id, against, p, only)).changes);
  return { ...first, changes: all, capped: first.pages > MAX_CHANGE_PAGES };
}

function FileTree({ fqdn, snap, host, older, onRestoreOnly }) {
  const params = new URLSearchParams(location.hash.split('?')[1] || '');
  const start = params.get('path');
  // ?only= and ?against= from a find's link: its marks, against the snapshot it compared with.
  const startKinds = new Set(older.length ? (params.get('only') || '').split(',').map((w) => MARK_OF[w]).filter(Boolean) : []);
  const startAgainst = older.find((s) => s.id === params.get('against'))?.id;
  const [open, setOpen] = useState(() => {
    const s = new Set(['/']);
    [...(snap.paths || []), ...(start ? [start] : [])].forEach((p) => { for (let x = trimSlash(p); x !== '/'; x = parentOf(x)) s.add(x); });
    return s;
  });
  const [dirs, setDirs] = useState({}); // folder → its entries as far as read
  const [before, setBefore] = useState({}); // older snapshot + folder → its entries there, for what was removed
  const asked = useRef(new Set());
  const [only, setOnly] = useState(startKinds.size > 0);
  const [kinds, setKinds] = useState(startKinds); // the marks shown, each on or off; none: every change
  const sel = [...kinds].sort().join(',');
  const [against, setAgainst] = useState(startAgainst || older[0]?.id || '');
  const ch = usePoll(() => (against ? loadChanges(fqdn, snap.id, against) : Promise.resolve(null)), [fqdn, snap.id, against], 0);
  // Past the first 10 000 changes, the shown marks' changes are asked for on their own: the server filters them (?only=).
  const capped = !!ch.data?.capped;
  const chk = usePoll(() => (kinds.size && capped ? loadChanges(fqdn, snap.id, against, [...kinds].map((m) => ONLY[m]).join(',')) : Promise.resolve(null)), [fqdn, snap.id, against, sel, capped], 0);
  const filtered = kinds.size > 0 && capped; // the tree shows chk's answer, not ch's
  const list = (filtered ? chk.data?.changes : ch.data?.changes) || [];
  const shownChanges = kinds.size ? list.filter((c) => kinds.has(c.modifier)) : list;
  const [q, setQ] = useState('');
  const find = useAction();
  const [diffAt, setDiffAt] = useState(null);
  const mayRestore = can(host, 'restore.new_dir');
  // The marks by path, how many changed below each folder, what each folder lost, the names in each folder that
  // changed or hold a change, and which of them are folders (restic diff ends a folder's path with /).
  const idx = useMemo(() => {
    const marks = new Map(), inside = new Map(), removed = new Map(), named = new Map(), folders = new Set();
    const name = (p) => p.slice(p.lastIndexOf('/') + 1);
    shownChanges.forEach((c) => {
      const p = trimSlash(c.path), d = parentOf(p);
      marks.set(p, c.modifier);
      if (c.path.endsWith('/')) folders.add(p);
      for (let x = d; ; x = parentOf(x)) { inside.set(x, (inside.get(x) || 0) + 1); if (x === '/') break; }
      // The change, and each folder above it, so it shows even when a folder on the way is past its parent's first 1 000.
      for (let x = p; x !== '/'; x = parentOf(x)) { const up = parentOf(x); named.set(up, (named.get(up) || new Set()).add(name(x))); }
      if (c.modifier === '-') removed.set(d, [...(removed.get(d) || []), name(p)]);
    });
    return { marks, inside, removed, named, folders };
  }, [ch.data, chk.data, sel]);
  const read = (p, page = 1) => {
    asked.current.add(p + '#' + page);
    api.files(fqdn, snap.id, p, page).then(
      (d) => setDirs((m) => ({ ...m, [p]: { ...d, entries: page > 1 && m[p] ? m[p].entries.concat(d.entries) : d.entries } })),
      (err) => setDirs((m) => ({ ...m, [p]: { error: err, entries: [] } })));
  };
  // Open folders are read once; a folder that lost entries is read in the older snapshot too, for their metadata. A
  // removed folder is not in this snapshot: its entries are all removed ones, read in the older snapshot only.
  useEffect(() => {
    open.forEach((p) => { if (idx.marks.get(p) !== '-' && !asked.current.has(p + '#1')) read(p); });
    if (against) idx.removed.forEach((_, d) => {
      const k = against + ':' + d;
      if (open.has(d) && !asked.current.has('before:' + k)) {
        asked.current.add('before:' + k);
        api.files(fqdn, against, d, 1).then((x) => setBefore((m) => ({ ...m, [k]: x.entries })), () => {});
      }
    });
  });
  const toggle = (p) => { const s = new Set(open); if (s.has(p)) s.delete(p); else s.add(p); setOpen(s); };
  const showOnly = (ks = new Set()) => {
    // The folders with changes (of those marks) open, the shallowest first, at most 30 at once.
    const dirs = new Set();
    list.filter((c) => !ks.size || ks.has(c.modifier)).forEach((c) => { for (let d = parentOf(trimSlash(c.path)); ; d = parentOf(d)) { dirs.add(d); if (d === '/') break; } });
    const add = [...dirs].sort((x, y) => x.split('/').length - y.split('/').length).slice(0, 30);
    setOpen(new Set([...open, ...add]));
    setOnly(true);
    setKinds(ks);
  };
  // A mark's count turns its changes on or off; with none on, every change shows.
  const toggleKind = (k) => { const ks = new Set(only ? kinds : []); if (ks.has(k)) ks.delete(k); else ks.add(k); showOnly(ks); };
  // Opened from a find's link with ?only=: its folders open once the marks are read.
  const opened = useRef(false);
  useEffect(() => { if (startKinds.size && ch.data && !opened.current) { opened.current = true; showOnly(startKinds); } }, [ch.data]);
  // Past 10 000 changes, the marks' own list comes after the click: its folders open when it does.
  useEffect(() => { if (chk.data && only) showOnly(kinds); }, [chk.data]);
  const expandAll = () => setOpen(new Set([...open, ...Object.values(dirs).flatMap((d) => (d.entries || []).filter((n) => n.type === 'dir').map((n) => n.path))].slice(0, 400)));
  const rows = [];
  const walk = (dir, depth, removedDir = false) => {
    const d = removedDir ? { entries: [], page: 1, pages: 1 } : dirs[dir];
    if (!d) { rows.push({ note: 'Reading the folder…', depth }); return; }
    if (d.error) { rows.push({ error: d.error, depth }); return; }
    const here = new Set(d.entries.map((n) => n.name));
    // Changed entries not among those read: the removed ones, from the older snapshot; and in Only changes, the ones
    // past the folder's first 1 000, which it shows without reading the rest.
    const extra = [...(idx.named.get(dir) || [])].filter((name) => !here.has(name) && (only || idx.marks.get(childOf(dir, name)) === '-')).map((name) => {
      const p = childOf(dir, name), gone = idx.marks.get(p) === '-';
      const old = gone ? (before[against + ':' + dir] || []).find((x) => x.name === name) : null;
      return { ...(old || { name, type: idx.folders.has(p) || idx.inside.has(p) ? 'dir' : '' }), name, path: p, gone };
    });
    const list = [...d.entries, ...extra].sort((x, y) => (x.name < y.name ? -1 : x.name > y.name ? 1 : 0));
    list.forEach((n) => {
      const mark = idx.marks.get(n.path);
      const isDir = n.type === 'dir';
      if (only && !mark && !(isDir && idx.inside.get(n.path))) return;
      const isOpen = isDir && open.has(n.path);
      rows.push({ n, mark, depth, isDir, isOpen });
      if (n.path === diffAt) rows.push({ diff: n.path, depth });
      if (isOpen) walk(n.path, depth + 1, !!n.gone);
    });
    if (!only && d.page < d.pages) rows.push({ more: d.total - d.entries.length, dir, page: d.page, depth });
  };
  walk('/', 0);
  const found = (find.done || []).flatMap((f) => f.matches || []);
  const cd = ch.data;
  const shownData = filtered ? chk.data : cd; // the answer the tree shows, for its limit
  const tipFor = (k) => (kinds.has(k) ? (kinds.size === 1 ? 'Show every change again' : 'Hide ' + WHAT[k]) : (kinds.size ? 'Show ' + WHAT[k] + ' too' : 'Show only ' + WHAT[k]));
  const chip = (k, n) => n > 0 && html`<button type="button" class=${'chg ' + CHANGE[k][0] + (kinds.has(k) ? ' on' : '')} aria-pressed=${kinds.has(k) ? 'true' : 'false'}
    data-tip=${tipFor(k)} onClick=${() => toggleKind(k)}>${CHANGE[k][1].split(' ')[0]} ${n}</button>`;
  const row = ({ n, mark, depth, isDir, isOpen, path }) => html`<div class=${'trow' + (n.gone ? ' gone' : '')} key=${n.path}>
    <span class="tname" style=${`padding-left:${depth * 18}px`}>
      ${isDir ? html`<button type="button" class="twist" aria-expanded=${isOpen ? 'true' : 'false'} aria-label=${(isOpen ? 'Close ' : 'Open ') + n.path} onClick=${() => toggle(n.path)}>${isOpen ? '▾' : '▸'}</button>${folderIcon(13)}` : html`<span class="tpad"></span>`}
      <span class=${path ? 'mono' : ''}>${path ? n.path : n.name}${isDir && !path ? '/' : ''}</span>
      ${isDir && !isOpen && idx.inside.get(n.path) > 0 && html`<span class="inside">${idx.inside.get(n.path)} changed inside</span>`}</span>
    <span>${mark && CHANGE[mark] && html`<span class=${'chg ' + CHANGE[mark][0]} data-tip=${CHANGE[mark][2]}>${CHANGE[mark][1]}</span>`}</span>
    <span class="tmeta">${n.permissions || ''}</span><span class="tmeta">${n.type ? `${n.user || n.uid}:${n.group || n.gid}` : ''}</span>
    <span class="tmeta" style="text-align:right">${n.type && n.type !== 'dir' ? bytes(n.size) : ''}</span><span class="tmeta">${n.mtime ? fmtTime(n.mtime) : ''}</span>
    <span class="row" style="justify-content:flex-end;gap:.5rem">${mark === 'M' && !isDir && mayRestore && against && html`<button type="button" class="link small-link" onClick=${() => setDiffAt(diffAt === n.path ? null : n.path)}>Diff…</button>`}
      ${!n.gone && mayRestore && html`<button type="button" class="link small-link" data-tip=${'Restore only ' + n.path + (isDir ? ', and what is in it' : '')} onClick=${() => onRestoreOnly(n.path)}>Restore…</button>`}</span>
  </div>`;
  return html`
    <${FindBox} cls="tabpanel" title="Find in this snapshot" placeholder="A name or pattern in this snapshot, e.g. nginx.conf or *.yaml" busy=${find.busy}
        onFind=${(query, t) => { setQ(t); find.run(() => api.find(fqdn, { ...query, snapshot: snap.id })); }} onClear=${() => { setQ(''); find.reset(); }}>
      ${find.busy && html`<${Loading} what="this snapshot" />`}
      ${find.done && html`<p class="muted small-text" style="margin:.45rem 0 0">${found.length ? `${found.length} ${found.length === 1 ? 'match' : 'matches'}, in the tree below` : `Nothing in this snapshot matches “${q}”.`}</p>`}
    <//>
    <section class="list">
    <div class="treebar">
      <span class="seg"><button type="button" class=${only ? '' : 'on'} onClick=${() => { setOnly(false); setKinds(new Set()); }}>All files</button><button type="button" class=${only ? 'on' : ''} disabled=${!cd} onClick=${() => showOnly()}>Only changes${cd ? html` <b>${cd.total}</b>` : ''}</button></span>
      <button type="button" class="link" onClick=${expandAll}>Expand all</button><button type="button" class="link" onClick=${() => setOpen(new Set(['/']))}>Collapse all</button>
      <span class="muted row" style="margin-left:auto;gap:.35rem">${older.length ? html`Changes against
        <select value=${against} onChange=${(e) => setAgainst(e.target.value)} aria-label="The older snapshot to compare with">
          ${older.map((s, i) => html`<option value=${s.id}>${s.short_id} · ${fmtTime(s.time)}${i === 0 ? ' (the one before)' : ''}</option>`)}</select>
        ${cd && html`<span class=${'chgs' + (kinds.size ? ' picked' : '')}>${chip('+', cd.added)}${chip('-', cd.removed)}${chip('M', cd.content_changed)}${chip('U', cd.metadata_changed)}${chip('T', cd.type_changed)}</span>${cd.total === 0 ? 'nothing changed' : ''}`}`
        : 'The job’s first snapshot: nothing to compare it with.'}</span>
    </div>
    <${ErrorBox} error=${ch.error || (filtered && chk.error) || find.error} />
    ${filtered && !chk.data && !chk.error && html`<${Loading} what="those changes" />`}
    ${shownData?.capped && html`<div class="banner info">The first ${(MAX_CHANGE_PAGES * 1000).toLocaleString('en')} of ${shownData.total.toLocaleString('en')} ${filtered ? 'shown ' : ''}changes are marked; <code>holdfast snapshot changes${filtered ? ' --only ' + [...kinds].map((m) => ONLY[m]).join(',') : ''}</code> lists them all.</div>`}
    <div class="scrollx"><div style="min-width:840px">
      <div class="trow head"><span>Name</span><span>Change</span><span>Mode</span><span>Owner</span><span style="text-align:right">Size</span><span>Modified</span><span></span></div>
      ${find.done ? html`
        <div class="trow note"><span class="muted">${found.length ? `${found.length} ${found.length === 1 ? 'match' : 'matches'} for “${q}” in this snapshot` : `Nothing in this snapshot matches “${q}”.`}
          <button type="button" class="link small-link" onClick=${() => { setQ(''); find.reset(); }}>Show the tree</button></span></div>
        ${found.map((n) => row({ n, mark: idx.marks.get(n.path), depth: 0, isDir: false, isOpen: false, path: true }))}`
      : rows.map((r) => r.n ? row(r)
        : r.diff ? html`<div class="trow note"><span style=${`padding-left:${r.depth * 18 + 34}px`}><${DiffOnHost} fqdn=${fqdn} id=${snap.id} against=${against} path=${r.diff} /></span></div>`
        : r.more ? html`<div class="trow note"><span class="muted" style=${`padding-left:${r.depth * 18 + 34}px`}>${r.more.toLocaleString('en')} more · <button type="button" class="link small-link" onClick=${() => read(r.dir, r.page + 1)}>show the next 1 000</button></span></div>`
        : r.error ? html`<div class="trow note"><span style=${`padding-left:${r.depth * 18 + 34}px`}><${ErrorBox} error=${r.error} /></span></div>`
        : html`<div class="trow note"><span class="muted" style=${`padding-left:${r.depth * 18 + 34}px`}>${r.note}</span></div>`)}
      ${!find.done && only && cd && cd.total === 0 && html`<div class="trow note"><span class="muted">Nothing changed against the older snapshot.</span></div>`}
    </div></div>
    <div class="legend">${Object.entries(CHANGE).map(([k, [cls, label]]) => html`<span><span class=${'chg ' + cls}>${label.split(' ')[0]}</span> ${label.split(' ').slice(1).join(' ')}</span>`)}
      <span>restic diff’s marks against the older snapshot; hover one for what it means. Names and metadata only: to read a file, restore it where the agent runs.</span></div>
    </section>`;
}

function DiffOnHost({ fqdn, id, against, path }) {
  const act = useAction();
  const [status, setStatus] = useState(null);
  useEffect(() => {
    if (!act.done) return;
    const t = setInterval(async () => {
      try {
        const st = await api.restorePairStatus(fqdn, act.done.commands[0], act.done.commands[1], act.done.path);
        setStatus(st);
        if (st.status !== 'queued') clearInterval(t);
      } catch (err) { setStatus({ status: 'failed', error: err.message }); clearInterval(t); }
    }, 2000);
    return () => clearInterval(t);
  }, [act.done]);
  return html`<span>
    <button class="small" disabled=${act.busy || act.done} onClick=${() => act.run(() => api.restorePair(fqdn, id, { path, against }))}>Restore both versions to diff where the agent runs</button>
    <${ErrorBox} error=${act.error} />
    ${act.done && !status && html`<span class="muted"> queued…</span>`}
    ${status && status.status === 'queued' && html`<span class="muted"> waiting for the agent…</span>`}
    ${status && status.status === 'failed' && html`<div class="banner error">${status.error}</div>`}
    ${status && status.status === 'done' && html`<div class="banner ok">Both versions are on ${fqdn}, readable by root only. Compare them there:<pre>${status.diff}</pre></div>`}
  </span>`;
}

// SiteBanner is one site's word on a snapshot that is not simply kept: its deletion waits, with Cancel, or it is gone.
function SiteBanner({ where, s, mayDelete, onCancel }) {
  if (!s) return null;
  if (s.gone_at) {
    const f = fate(s);
    return html`<div class=${'banner ' + (f.kind === 'error' ? 'error' : 'info')}><span>${where}: ${f.text}</span></div>`;
  }
  if (s.deletion_requested_at) {
    return html`<div class="banner warning"><span>${where}: deletion asked ${fmtTime(s.deletion_requested_at)}${s.deletion_requested_by ? ` by ${s.deletion_requested_by}` : ''}${s.deletion_reason ? ` (“${s.deletion_reason}”)` : ''}; restic forgets it once its 7 days have passed.</span>
      ${mayDelete && html` <button class="small" onClick=${onCancel}>Cancel the deletion</button>`}</div>`;
  }
  return null;
}

export function Snapshot({ fqdn, id, tab, vault, hosts, settings }) {
  const all = usePoll(() => api.snapshots(fqdn, { all: true }), [fqdn], 30000);
  const hostPoll = usePoll(() => api.host(fqdn), [fqdn], 0);
  // With an off-site bucket: the snapshot's copy in site B, its state there, Restore from it, and deleting it (decision 053).
  const withOff = !vault && !!hostPoll.data?.offsite;
  const listB = usePoll(() => (withOff ? api.offsiteSnapshots(fqdn, { all: true }) : Promise.resolve([])), [fqdn, withOff], 60000);
  const [sel, setSel] = useState(EVERYTHING);
  const [dlg, setDlg] = useState(false);
  const [deleted, setDeleted] = useState(null);
  const act = useAction();
  if (all.error || hostPoll.error) return html`<${ErrorBox} error=${all.error || hostPoll.error} />`;
  if (!all.data || !hostPoll.data || (withOff && !listB.data && !listB.error)) return html`<${Loading} what="the snapshot" />`;
  // The off-site pages restore nothing themselves: a restore from off-site is asked on the agent's own page (decision 039).
  const host = { data: vault ? { ...hostPoll.data, actions: (hostPoll.data.actions || []).filter((a) => !a.startsWith('restore.')) } : hostPoll.data };
  const h = host.data;
  const off = withOff && !!listB.data;
  const copies = off ? copiesByOriginal(listB.data) : new Map();
  let snap = all.data.find((s) => s.id.startsWith(id));
  // A snapshot site A has no record of any more, whose copy site B still holds: its page restores from the copy.
  const bOnly = !snap && off ? [...copies.entries()].find(([orig]) => orig.startsWith(id)) : null;
  if (bOnly) snap = { id: bOnly[0], short_id: bOnly[0].slice(0, 8), time: bOnly[1].time, job_id: bOnly[1].job_id, paths: bOnly[1].paths, tags: bOnly[1].tags, gone_at: bOnly[1].time, deleted_by_holdfast: true, unknown: true };
  if (!snap) return html`<h1>Snapshot ${id}</h1><div class="banner error">No snapshot with this ID exists in this repository.</div>`;
  const copy = off ? copies.get(snap.id) || null : null;
  const oj = off ? h.offsite.jobs.find((x) => x.id === snap.job_id) : null;
  const p = point(snap.unknown ? null : snap, copy, off, !!oj?.excluded, snap.id);
  const aGone = p.sa === 'deleted';
  const bHolds = off && (p.sb === 'copied' || p.sb === 'waits');
  // A removed PostgreSQL job's dumps still restore into a database: the snapshot list carries what the job was.
  const job = h.jobs.find((j) => j.id === snap.job_id) || (snap.postgresql ? { id: snap.job_id, engine: 'postgresql', postgresql: snap.postgresql, removed: true } : undefined);
  const pg = isPG(job);
  const older = all.data.filter((s) => s.job_id === snap.job_id && !s.gone_at && cmpTime(s.time, snap.time) < 0);
  const base = link('agents', fqdn, 'snapshots', snap.id);
  const t = tab === 'changes' ? 'files' : tab; // Changes is part of Files now; its old address opens Files
  const mayDelete = can(h, 'snapshot.delete');
  const canDelete = mayDelete && (p.sa === 'kept' || p.sb === 'copied');
  const live = (b) => b && b.id && !b.gone_at ? b : null;
  // Files, with what changed, reads the snapshot in site A; Restore reads it there, or its copy in site B.
  const tabs = (pg ? [['restore', 'Restore', 'restore.new_dir']] : aGone ? (bHolds ? [['restore', 'Restore', 'restore.new_dir']] : [])
    : [['files', 'Files', 'browse'], ['restore', 'Restore', 'restore.new_dir']]).filter(([, , perm]) => can(h, perm));
  const shown = tabs.some(([k]) => k === t) ? t : tabs[0]?.[0];
  const f = fate(snap);
  const reload = () => { all.reload(); listB.reload(); };
  return html`
    <div class="spread">
      <div style="min-width:0">
        ${pg ? html`<h1 class="row" style="gap:.6rem">${job.postgresql.globals ? 'Roles and other globals' : html`Dump of ${job.postgresql.database}`} <span class="pill">${dbIcon(12)} ${job.postgresql.connection}</span></h1>
            <p class="muted">Snapshot <span class="mono">${snap.short_id}</span> · <a href=${link('agents', fqdn)}>${fqdn}</a> · <a href=${link('agents', fqdn, 'jobs', snap.job_id)}>${snap.job_id}</a> · ${fmtTime(snap.time)} · <code>${dumpFile(job)}</code> ${bytes(snap.total_bytes ?? copy?.total_bytes)}</p>`
          : html`<h1>Snapshot <span class="mono">${snap.short_id}</span></h1>
            <p class="muted"><a href=${link('agents', fqdn)}>${fqdn}</a> · ${snap.job_id ? html`<a href=${link('agents', fqdn, 'jobs', snap.job_id)}>${snap.job_id}</a>` : 'not made by Holdfast'} · ${fmtTime(snap.time)} · ${snap.total_files ?? '—'} files · ${bytes(snap.total_bytes)} · ${(snap.paths || []).map((x) => html`<code>${x}</code> `)}</p>`}
        ${snap.original && html`<p class="muted">A copy of <span class="mono">${snap.original.slice(0, 8)}</span> in site A.</p>`}
        ${off && html`<dl class="facts head"><dt><${SiteTag} /></dt><dd>${WORD_A[p.sa]}</dd>
          <dt><${SiteTag} b /></dt><dd>${WORD_B[p.sb]}${copy ? html` (copy <span class="mono">${p.copyShort}</span>)` : ''}</dd></dl>`}
        ${!aGone && (snap.kept_by || []).length > 0 && html`<p class="muted">Kept: ${snap.kept_by.join(', ')}</p>`}
      </div>
      <div class="row">
        ${canDelete && html`<button class="danger-line" onClick=${() => setDlg(true)}>Delete…</button>`}
        <${Menu} label="More snapshot actions" items=${[
          { label: 'Copy the full ID', run: () => { try { navigator.clipboard.writeText(snap.id).catch(() => {}); } catch { /* not allowed here */ } } },
          snap.job_id && { label: 'Back to the job’s calendar', href: link('agents', fqdn, 'jobs', snap.job_id) },
        ]} />
      </div>
    </div>
    ${!snap.unknown && (snap.gone_at || snap.deletion_requested_at) ? html`<${SiteBanner} where=${off ? html`<${SiteTag} />` : 'This snapshot'} s=${snap} mayDelete=${mayDelete}
        onCancel=${() => act.run(() => api.cancelDeletion(fqdn, snap.id)).then(reload)} />`
      : !aGone && f.text && f.kind !== 'ok' && html`<div class=${'banner ' + (f.kind || 'info')}><span>${f.text}</span></div>`}
    ${copy && html`<${SiteBanner} where=${html`<${SiteTag} b /> copy ${p.copyShort}`} s=${copy} mayDelete=${mayDelete} onCancel=${() => act.run(() => api.offsiteCancelDeletion(fqdn, copy.id)).then(reload)} />`}
    ${aGone && !bHolds && html`<div class="banner info"><span>Nothing is left to restore: ${off ? 'neither site holds it any more' : 'it is deleted'}.</span></div>`}
    ${aGone && bHolds && html`<div class="banner info"><span>Site B still holds it: restore from site B’s copy below.</span></div>`}
    ${withOff && listB.error && html`<div class="banner warning">Site B's copies could not be read: ${listB.error.message}</div>`}
    <${ErrorBox} error=${act.error} />
    ${deleted && html`<div class="banner warning">${deleted.now ? 'Deleting now: the maintenance run forgets it, and Config history lists it.' : 'Deletion asked: restic forgets it once its 7 days have passed. Until then you can cancel.'}</div>`}
    ${tabs.length > 0 && html`<div class="tabs">${tabs.map(([k, label]) => html`<a class=${shown === k ? 'on' : ''} href=${base + '/' + k}>${label}</a>`)}</div>
      ${shown === 'files' && html`<${FileTree} fqdn=${fqdn} snap=${snap} host=${h} older=${older} onRestoreOnly=${(x) => { setSel(onlyThis(x)); location.hash = base + '/restore'; }} />`}
      ${shown === 'restore' && (pg ? html`<${PGRestore} fqdn=${fqdn} snap=${snap} host=${h} job=${job} copy=${live(copy)} aGone=${aGone} settings=${settings} />`
        : html`<${Restore} fqdn=${fqdn} snap=${snap} host=${h} hosts=${hosts} sel=${sel} setSel=${setSel} copy=${live(copy)} aGone=${aGone} />`)}`}
    ${!pg && !can(h, 'browse') && html`<p class="muted">File names are for editors and admins (decision 033).</p>`}
    ${dlg && html`<${DeleteDialog} fqdn=${fqdn} points=${[p]} off=${off} site=${p.sa === 'kept' ? 'a' : 'b'}
      onClose=${() => setDlg(false)} onDone=${(r) => { setDlg(false); setDeleted(r); reload(); }} />`}`;
}

