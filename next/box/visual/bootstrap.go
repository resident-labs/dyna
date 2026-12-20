package visual

import (
	_ "embed"
	"encoding/json"
)

// Enforce the opaque origin even when someone opens the file URL outside the app.
const CSP = "sandbox allow-scripts allow-forms allow-downloads allow-popups allow-popups-to-escape-sandbox allow-modals; frame-ancestors 'self'"

//go:embed bootstrap.js
var bootstrap string

// PrepareHTML runs before any authored content. A leading script opens the implicit
// head; the HTML parser merges subsequent html/body attributes and ignores a second doctype.
func PrepareHTML(doc []byte) []byte {
	return append([]byte("<!doctype html><meta charset=utf-8><script>"+bootstrap+"</script>"), doc...)
}

// srcdoc would inherit the app's strict script policy. Serve a sandboxed document
// instead and transfer fenced HTML directly to it, without posting it to the server.
var InlineShell = func() string {
	prefix, _ := json.Marshal(string(PrepareHTML(nil)))
	return `<!doctype html><script>
addEventListener('message', event => {
  if (event.source !== parent || typeof event.data?.html !== 'string') return;
  document.open();
  document.write(` + string(prefix) + ` + event.data.html);
  document.close();
});
parent.postMessage({visual:'ready'}, '*');
</script>`
}()
