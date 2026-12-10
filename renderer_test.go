package main

import (
	"os/exec"
	"strings"
	"testing"
)

func TestTerminalLinks(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Fatal("node is required for renderer security tests")
	}
	page, err := webFS.ReadFile("web/index.html")
	if err != nil {
		t.Fatal(err)
	}
	source := string(page)
	esc := source[strings.Index(source, "function escHtml("):strings.Index(source, "// Every request carries")]
	links := source[strings.Index(source, "let fileRoots=[];"):strings.Index(source, "// ---------- ANSI")]
	test := `
const assert=require('node:assert/strict');
fileRoots=['/allowed'];
const output=terminalLinks('<img src=x onerror="alert(1)"> https://example.com/?x=1&y=2 /allowed/report.md <script>alert(2)</script>');
assert(!output.includes('<img'));assert(!output.includes('<script'));
assert(output.includes('href="https://example.com/?x=1&amp;y=2"'));
assert(output.includes('href="/files/view?path=%2Fallowed%2Freport.md"'));
assert.equal((output.match(/target="_blank" rel="noopener noreferrer"/g)||[]).length,2);
for(const value of ['javascript:alert(1)','/outside/report.md','/allowed-other/report.md','/allowed/../report.md'])assert(!terminalLinks(value).includes('<a '));
for(const value of ['https://example.com/" onclick="alert(1)','/allowed/x" onmouseover="alert(1)','https://example.com/<svg/onload=alert(1)>', "https://example.com/' onfocus='alert(1)", '&lt;script&gt;']){
 const html=terminalLinks(value);
 assert(!/<(?:script|svg|img)\b/i.test(html));
 assert(!/<a[^>]+ (?:onclick|onmouseover|onfocus)=/i.test(html));
}
const balanced='https://en.wikipedia.org/wiki/Go_(programming_language)';
assert(terminalLinks(balanced).includes('href="'+balanced+'"'));
assert(terminalLinks('('+balanced+').').includes('href="'+balanced+'"'));
assert(terminalLinks('https://example.com/a(b(c))').includes('href="https://example.com/a(b(c))"'));
fileRoots=[];assert(!terminalLinks('/allowed/report.md').includes('<a '));
`
	cmd := exec.Command(node, "-e", esc+links+test)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("renderer test failed: %s", out)
	}
}
