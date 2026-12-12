// Loaded only on Edit script. The language parser highlights and checks the document without running it.
import { closeBrackets, closeBracketsKeymap } from "@codemirror/autocomplete";
import { defaultKeymap, history, historyKeymap, indentMore, indentLess, redo, redoDepth, undo, undoDepth } from "@codemirror/commands";
import { javascript } from "@codemirror/lang-javascript";
import { HighlightStyle, bracketMatching, indentOnInput, syntaxHighlighting, syntaxTree } from "@codemirror/language";
import { linter, type Diagnostic } from "@codemirror/lint";
import { openSearchPanel, search, searchKeymap } from "@codemirror/search";
import { EditorState } from "@codemirror/state";
import { EditorView, highlightActiveLine, highlightActiveLineGutter, keymap, lineNumbers } from "@codemirror/view";
import { tags } from "@lezer/highlight";
import styles from "./workflow-editor.css?inline";

// In a shadow root CodeMirror mounts its rules as constructed stylesheets rather than inline <style> tags,
// keeping the app's strict CSP. Dyna's fonts and live theme variables inherit from the host.
const sheet = new CSSStyleSheet();
sheet.replaceSync(styles);

const colors = HighlightStyle.define([
  { tag: tags.keyword, color: "var(--code-keyword)" },
  { tag: [tags.string, tags.regexp], color: "var(--code-string)" },
  { tag: [tags.number, tags.bool, tags.null], color: "var(--code-number)" },
  { tag: [tags.function(tags.variableName), tags.function(tags.propertyName), tags.className], color: "var(--code-title)" },
  { tag: tags.comment, color: "var(--code-comment)" },
]);

// Lezer accepts Dyna's top-level await, return and export const meta. Its error nodes are hints, not an Apply gate.
const syntax = linter(({ state }) => {
  const errors: Diagnostic[] = [];
  syntaxTree(state).iterate({ enter({ type, from, to }) {
    if (type.isError) errors.push({ from, to, severity: "error", message: `Check the syntax on line ${state.doc.lineAt(from).number}.` });
  } });
  return errors;
});

export function createEditor(parent: HTMLElement, script: string, change: (dirty: boolean, undo: boolean, redo: boolean) => void) {
  const state = EditorState.create({ doc: script, extensions: [
    javascript(), syntaxHighlighting(colors), syntax, history(), lineNumbers(), highlightActiveLineGutter(), highlightActiveLine(),
    indentOnInput(), closeBrackets(), bracketMatching(), search({ top: true }), EditorView.lineWrapping,
    EditorView.contentAttributes.of({ "aria-label": "Workflow JavaScript", "aria-description": "Tab indents. Shift+Tab with no selection leaves the editor.", autocapitalize: "off", autocorrect: "off" }),
    keymap.of([...searchKeymap, ...closeBracketsKeymap, ...defaultKeymap, ...historyKeymap,
      { key: "Tab", run: indentMore, shift: view => !view.state.selection.main.empty && indentLess(view) },
    ]),
    EditorView.updateListener.of(update => {
      if (update.docChanged) change(!update.state.doc.eq(state.doc), undoDepth(update.state) > 0, redoDepth(update.state) > 0);
    }),
  ] });
  const root = parent.shadowRoot ?? parent.attachShadow({ mode: "open" });
  root.adoptedStyleSheets = [sheet];
  const view = new EditorView({ parent: root, root, state });
  if (matchMedia("(pointer: fine)").matches) view.focus();
  return {
    script: () => view.state.doc.sliceString(0, undefined, script.includes("\r\n") ? "\r\n" : "\n"),
    find: () => openSearchPanel(view),
    undo: () => { undo(view); view.focus(); },
    redo: () => { redo(view); view.focus(); },
    destroy: () => view.destroy(),
  };
}
