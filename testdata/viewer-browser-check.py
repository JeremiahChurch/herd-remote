#!/usr/bin/env python3
"""Synthetic clipboard checks in an existing, isolated Shuttle session.

Usage: python3 testdata/viewer-browser-check.py <session-cdp> <test-server-base>
Start TestViewerWalkthrough first. This never reads cookies or signs in to Slack.
"""
import json
import subprocess
import sys

cdp, base = sys.argv[1:]


def run(*args):
    result = subprocess.run(['agent-browser', '--cdp', cdp, *args], check=True,
                            capture_output=True, text=True)
    return result.stdout.strip()


def evaluate(script):
    return json.loads(run('eval', script))


results = []
for width, height in [(1280, 900), (390, 844)]:
    run('set', 'viewport', str(width), str(height))
    run('open', base + '/test-entry')
    run('wait', '--fn', '!document.querySelector("[data-copy=markdown]").disabled')
    state = evaluate('''({origin:location.origin, secure:isSecureContext,
      clipboard:typeof navigator.clipboard, overflow:document.documentElement.scrollWidth>innerWidth,
      explorer:!!document.getElementById('viewer-explorer')})''')
    assert not state['secure'] and state['clipboard'] == 'undefined', state
    assert not state['overflow'] and not state['explorer'], state
    evaluate('''fetch('/files/raw?path='+encodeURIComponent(document.getElementById('viewer-tools').dataset.path))
      .then(r=>r.text()).then(text=>{window.viewerFixtureSource=text;
      const sink=document.createElement('textarea');sink.id='paste-check';sink.setAttribute('aria-label','Paste verification');
      document.body.append(sink);return true;})''')
    for mode, expected in [('markdown', 'window.viewerFixtureSource'),
                           ('slack', 'markdownForSlack(window.viewerFixtureSource)'),
                           ('windows', 'document.getElementById("viewer-tools").dataset.windows')]:
        run('click', '[data-copy="' + mode + '"]')
        run('fill', '#paste-check', '')
        run('press', 'Control+v')
        assert evaluate('document.getElementById("paste-check").value === ' + expected), mode
        assert evaluate('document.getElementById("viewer-copy-status").textContent.endsWith(": copied.")'), mode
    evaluate('''(()=>{const main=document.querySelector('main'),range=document.createRange();
      range.selectNodeContents(main.querySelector('p'));const selection=window.getSelection();
      selection.removeAllRanges();selection.addRange(range);return true;})()''')
    run('click', '[data-copy="selection"]')
    run('fill', '#paste-check', '')
    run('press', 'Control+v')
    assert evaluate('document.getElementById("paste-check").value.includes("**Bold summary**")'), 'selection'
    # Force the browser failure path without changing product code.
    evaluate('window.savedCopyCommand=document.execCommand;document.execCommand=()=>false;true')
    run('click', '[data-copy="markdown"]')
    assert evaluate('document.getElementById("viewer-copy-manual").value===window.viewerFixtureSource'), 'manual'
    evaluate('document.execCommand=window.savedCopyCommand;document.getElementById("viewer-copy-manual").remove();document.getElementById("paste-check").remove();true')
    state.update(width=width, height=height, raw=True, slack=True, windows=True, selection=True, manual=True)
    results.append(state)
print(json.dumps(results, indent=2))
