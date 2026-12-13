import { test } from "node:test";
import assert from "node:assert/strict";
import { FormDrafts } from "./form-drafts.ts";

test("an unfocused edited form keeps a reload from losing its draft", () => {
  const forms = new FormDrafts();
  const control = { type: "text", value: "old" };
  forms.focus(control);
  control.value = "new";
  forms.input(control);
  assert.equal(forms.pending([control]), true);
  control.value = "old";
  forms.input(control);
  assert.equal(forms.pending([control]), false);
  const scope = { type: "checkbox", value: "on", checked: false };
  forms.focus(scope);
  scope.checked = true;
  forms.input(scope);
  assert.equal(forms.pending([control, scope]), true);
  scope.checked = false;
  forms.input(scope);
  assert.equal(forms.pending([control, scope]), false);
});

test("only an edited control still in the document holds a reload", () => {
  const forms = new FormDrafts();
  const edited = { type: "textarea", value: "" };
  forms.focus(edited);
  edited.value = "new";
  forms.input(edited);
  const replacement = { ...edited };
  assert.equal(forms.pending([replacement]), false);
  assert.equal(forms.pending([replacement, edited]), true);
  edited.value = ""; // The app reset the form without another input event.
  assert.equal(forms.pending([edited]), false);
});
