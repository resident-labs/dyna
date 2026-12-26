// The engine's rule for a SOUL.md (contract/soul.go), said while the user types. An empty one brings the default back.
export function soulProblem(text: string): string | undefined {
  const words = text.trim().split(/\s+/).filter(Boolean).length;
  return words > 200 ? `Use at most 200 words. This has ${words}.` : undefined;
}
