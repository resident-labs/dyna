package tools

func visualActions() []BoxAction {
	return []BoxAction{
		{Tool: "visual", Name: "preview", Handler: VisualPreview, Request: typ[PreviewRequest](), Help: "Preview an HTML file in Chromium. Returns a PNG path, content height and console messages.", CLI: []string{"visual preview"}},
	}
}
