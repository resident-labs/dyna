// The engine's rule for a member's perspective (contract/council.go), said while the owner types.
export function perspectiveProblem(text: string): string | undefined {
  const words = text.trim().split(/\s+/).filter(Boolean).length;
  return !words ? "Say where this member looks first." : words > 25 ? `Use at most 25 words. This has ${words}.` : undefined;
}
