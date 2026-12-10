'use strict';
// Keep code spans and fenced blocks literal while converting ordinary Markdown.
function slackInline(text, heading = false) {
  const literals = [];
  const keep = value => '\u0000' + (literals.push(value) - 1) + '\u0000';
  text = text.replace(/(`+)([\s\S]*?)\1/g, (_, ticks, code) => keep('`' + code + '`'));
  // Slack's API-only <url|label> syntax does not work on ordinary composer paste.
  text = text.replace(/!?\[([^\]]+)\]\(<?([^\s>]+)>?(?:\s+"[^"]*")?\)/g,
    (_, label, url) => keep(label + ' (' + url + ')'));
  text = text.replace(/\*\*(.+?)\*\*|__(.+?)__/g, (_, a, b) => keep(heading ? (a || b) : '*' + (a || b) + '*'));
  text = text.replace(/\*([^*\n]+)\*/g, '_$1_').replace(/~~(.+?)~~/g, '~$1~');
  for (let i = literals.length - 1; i >= 0; i--) text = text.split('\u0000' + i + '\u0000').join(literals[i]);
  return text;
}

function tableCells(line) {
  line = line.trim().replace(/^\|/, '').replace(/(?<!\\)\|$/, '');
  const cells = [];
  let cell = '', ticks = '';
  for (let i = 0; i < line.length; i++) {
    if (line[i] === '\\' && line[i + 1] === '|') { cell += '|'; i++; }
    else if (line[i] === '`') {
      let run = '`';
      while (line[i + 1] === '`') { run += '`'; i++; }
      if (!ticks) ticks = run;
      else if (ticks === run) ticks = '';
      cell += run;
    } else if (line[i] === '|' && !ticks) { cells.push(cell.trim()); cell = ''; }
    else cell += line[i];
  }
  cells.push(cell.trim());
  return cells;
}

function markdownForSlack(source) {
  const lines = source.replace(/\r\n?/g, '\n').split('\n'), out = [];
  let fence = '';
  for (let i = 0; i < lines.length; i++) {
    const line = lines[i], marker = line.match(/^\s{0,3}(`{3,}|~{3,})(.*)$/);
    if (marker) {
      if (!fence) { fence = marker[1]; out.push('```'); }
      else if (marker[1][0] === fence[0] && marker[1].length >= fence.length && !marker[2].trim()) { fence = ''; out.push('```'); }
      else out.push(line);
      continue;
    }
    if (fence || /^(?: {4}|\t)/.test(line)) { out.push(line); continue; }
    if (i + 1 < lines.length && line.includes('|') && /^\s*\|?\s*:?-{3,}:?\s*(?:\|\s*:?-{3,}:?\s*)+\|?\s*$/.test(lines[i + 1])) {
      const rows = [tableCells(line)]; i += 2;
      while (i < lines.length && lines[i].trim() && lines[i].includes('|')) rows.push(tableCells(lines[i++]));
      i--;
      const widths = rows[0].map((_, col) => Math.max(...rows.map(row => Array.from(row[col] || '').length)));
      const format = row => widths.map((width, col) => (row[col] || '') + ' '.repeat(width - Array.from(row[col] || '').length)).join('  ').trimEnd();
      out.push('```', format(rows[0]), widths.map(w => '-'.repeat(w)).join('  '), ...rows.slice(1).map(format), '```');
      continue;
    }
    if (/^\s{0,3}#{1,6}\s+/.test(line)) {
      out.push('*' + slackInline(line.replace(/^\s{0,3}#{1,6}\s+/, '').replace(/\s+#+\s*$/, ''), true) + '*');
    } else if (line.trim() && i + 1 < lines.length && /^\s{0,3}(?:=+|-+)\s*$/.test(lines[i + 1])) {
      out.push('*' + slackInline(line, true) + '*'); i++;
    } else out.push(slackInline(line.replace(/^(\s*)\*\s+/, '$1- ')));
  }
  return out.join('\n');
}

function selectionMarkdown(fragment) {
  function walk(node) {
    if (node.nodeType === 3) return node.textContent;
    const inner = Array.from(node.childNodes).map(walk).join('');
    const tag = (node.tagName || '').toLowerCase();
    if (/^h[1-6]$/.test(tag)) return '#'.repeat(Number(tag[1])) + ' ' + inner.trim() + '\n\n';
    if (tag === 'strong') return '**' + inner + '**';
    if (tag === 'em') return '*' + inner + '*';
    if (tag === 'del') return '~~' + inner + '~~';
    if (tag === 'a') return '[' + inner + '](' + node.getAttribute('href') + ')';
    if (tag === 'pre') return '\n```\n' + node.textContent.trimEnd() + '\n```\n';
    if (tag === 'code') return '`' + inner + '`';
    if (tag === 'br') return '\n';
    if (tag === 'li') return '- ' + inner.trim() + '\n';
    if (tag === 'p' || tag === 'ul' || tag === 'ol') return inner + '\n\n';
    if (tag === 'tr') return '| ' + Array.from(node.children).map(n => walk(n).trim()).join(' | ') + ' |\n';
    return inner;
  }
  return walk(fragment).trim();
}

async function copyViewerText(text) {
  // execCommand stays available on HTTP and preserves a trusted click gesture.
  const active = document.activeElement, selection = window.getSelection();
  const ranges = Array.from({length: selection.rangeCount}, (_, i) => selection.getRangeAt(i).cloneRange());
  const area = document.createElement('textarea');
  area.value = text; area.readOnly = true; area.setAttribute('aria-label', 'Text to copy');
  area.style.cssText = 'position:fixed;left:0;top:0;width:1px;height:1px;opacity:0;font-size:16px';
  document.body.append(area); area.focus(); area.select(); area.setSelectionRange(0, text.length);
  let copied = false;
  try { copied = document.execCommand('copy'); } catch (_) { /* Try the secure API next. */ }
  area.remove();
  if (active && active.focus) active.focus({preventScroll: true});
  selection.removeAllRanges(); ranges.forEach(range => selection.addRange(range));
  if (!copied && navigator.clipboard && window.isSecureContext) {
    try { await navigator.clipboard.writeText(text); copied = true; } catch (_) { /* Manual fallback below. */ }
  }
  return copied;
}

(function setupViewerToolbar() {
  const tools = document.getElementById('viewer-tools');
  if (!tools) return;
  const status = document.getElementById('viewer-copy-status');
  const path = tools.dataset.path;
  let source = '', savedSelection = '';
  document.addEventListener('selectionchange', () => {
    const selection = window.getSelection(), main = document.querySelector('main');
    if (selection.rangeCount && !selection.isCollapsed && main.contains(selection.anchorNode) && main.contains(selection.focusNode)) {
      savedSelection = selectionMarkdown(selection.getRangeAt(0).cloneContents());
    }
  });
  fetch('/files/raw?path=' + encodeURIComponent(path), {credentials:'same-origin'})
    .then(response => { if (!response.ok) throw new Error('unavailable'); return response.text(); })
    .then(text => {
      source = text;
      tools.querySelectorAll('[data-copy="markdown"],[data-copy="slack"]').forEach(button => { button.disabled = false; });
    }).catch(() => { status.textContent = 'Source unavailable. Reload the page to retry.'; });
  tools.querySelectorAll('[data-copy]').forEach(button => button.addEventListener('click', async () => {
    const mode = button.dataset.copy;
    let text = mode === 'windows' ? tools.dataset.windows : mode === 'slack' ? markdownForSlack(source) : mode === 'selection' ? savedSelection : source;
    if (mode === 'selection' && !text) { status.textContent = 'Select some document text first.'; return; }
    document.getElementById('viewer-copy-manual')?.remove();
    if (await copyViewerText(text)) status.textContent = button.textContent + ': copied.';
    else {
      status.textContent = 'Copy was blocked. Select this text and copy it manually.';
      const area = document.createElement('textarea'); area.id = 'viewer-copy-manual'; area.value = text; area.readOnly = true;
      area.setAttribute('aria-label', 'Text to copy manually'); tools.append(area); area.focus(); area.select();
    }
  }));
  const explorer = document.getElementById('viewer-explorer');
  if (explorer) explorer.addEventListener('click', async () => {
    explorer.disabled = true;
    try {
      const response = await fetch('/files/open-folder?path=' + encodeURIComponent(path), {method:'POST', credentials:'same-origin'});
      if (!response.ok) throw new Error('unavailable');
      status.textContent = 'Explorer request sent to this Windows desktop.';
    } catch (_) { status.textContent = 'Could not open Explorer. Copy the Windows path instead.'; }
    finally { explorer.disabled = false; }
  });
})();
