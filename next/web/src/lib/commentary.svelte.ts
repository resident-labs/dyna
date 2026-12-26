import { SvelteMap } from "svelte/reactivity";
import { call } from "./client.ts";
import type { CommentaryItem, TranscriptCommentaryRequest, TranscriptCommentaryResponse } from "./contract.gen.ts";

type Read = (request: TranscriptCommentaryRequest) => Promise<TranscriptCommentaryResponse>;
type Range = { low: number; high: number };

// The agents' work comments beside the feed's loaded events. It reads only what the window gained and, as agents write,
// only from the newest comment it has: comments never change, and a new one never stands before an older one. One read
// runs at a time.
export class RoomCommentary {
  readonly items = new SvelteMap<string, CommentaryItem>();
  readonly #room: string;
  readonly #read: Read;
  readonly #delay: number;
  #want: Range | undefined;
  #have: Range | undefined;
  #stale = false;
  #timer: ReturnType<typeof setTimeout> | undefined;
  #running = false;
  #closed = false;
  #again = false;
  constructor(room: string, read: Read = request => call("transcript.commentary", request), delay = 300) {
    this.#room = room; this.#read = read; this.#delay = delay;
  }

  // high is Infinity while the window follows the present.
  show(low: number, high: number): void {
    this.#want = { low, high };
    this.#schedule(0);
  }

  // Without a session, the stream reconnected and anything may have changed.
  changed(session?: string): void {
    if (!session) { this.#have = undefined; this.#again = this.#running; }
    else if (this.#want?.high === Infinity) this.#stale = true;
    else return;
    this.#schedule(this.#delay);
  }

  close(): void { this.#closed = true; clearTimeout(this.#timer); }

  #schedule(wait: number): void {
    if (this.#closed || this.#running || (this.#timer !== undefined && wait > 0)) return;
    clearTimeout(this.#timer);
    this.#timer = setTimeout(() => { this.#timer = undefined; void this.#sync(); }, wait);
  }

  async #sync(): Promise<void> {
    const want = this.#want;
    if (!want) return;
    this.#running = true;
    const stale = this.#stale;
    this.#stale = false;
    const have = this.#have && this.#have.low <= want.high && this.#have.high >= want.low ? this.#have : undefined;
    this.#have = undefined;
    let failed = false;
    try {
      if (!have) await this.#load(want);
      else {
        if (want.low < have.low) await this.#load({ low: want.low, high: have.low });
        if (want.high > have.high) await this.#load({ low: have.high, high: want.high });
        else if (stale) await this.#load({ low: Math.max(want.low, ...[...this.items.values()].map(item => item.seq)), high: want.high });
      }
      for (const [id, { seq }] of this.items) if (seq < want.low || seq > want.high) this.items.delete(id);
      // A reconnect during the read leaves #have empty on purpose: everything is read again.
      if (!this.#again) this.#have = want;
    } catch {
      failed = true;
    }
    this.#again = false;
    this.#running = false;
    if (failed) this.#schedule(5000);
    else if (this.#stale || !this.#have || this.#want !== want) this.#schedule(this.#delay);
  }

  async #load({ low, high }: Range): Promise<void> {
    let after: number | undefined;
    do {
      const page = await this.#read({ room: this.#room, fromSeq: low, ...high < Infinity && { throughSeq: high }, after });
      if (this.#closed) return;
      for (const item of page.items ?? []) if (!this.items.has(item.id)) this.items.set(item.id, item);
      after = page.next;
    } while (after !== undefined);
  }
}
