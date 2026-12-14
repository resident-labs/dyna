// Form controls keep their starting value until they leave the page.
type FormControl = { type: string; value: string; checked?: boolean };
const formValue = (control: FormControl): string | boolean =>
  control.type === "checkbox" || control.type === "radio" ? control.checked ?? false : control.value;
export class FormDrafts {
  private initial = new WeakMap<FormControl, string | boolean>();
  private changed = new WeakSet<FormControl>();

  focus(control: FormControl): void {
    if (!this.initial.has(control)) this.initial.set(control, formValue(control));
  }
  input(control: FormControl): void {
    if (formValue(control) === this.initial.get(control)) this.changed.delete(control);
    else this.changed.add(control);
  }
  // Only a new build needs this check. Walk the live controls then, rather than
  // holding every edited control (and its view) until the next build arrives.
  pending(controls: Iterable<FormControl>): boolean {
    for (const control of controls) {
      if (this.changed.has(control) && formValue(control) !== this.initial.get(control)) return true;
    }
    return false;
  }
}
