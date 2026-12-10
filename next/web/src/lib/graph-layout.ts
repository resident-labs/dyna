// A workflow run's graph, laid out with no layout library: the script already names the columns (phases) and rows (lanes).
// Columns are phases in the order they first ran, and rows are lanes in the order they first ran. Columns that share a lane share
// their rows, so an item's chain through a pipeline stays on one line even while later stages are half full; a column that shares
// no lane with another is centred on its own. A lane-less node sits centred in its column, below any laned ones. A lane with two
// nodes in one column (a retry, a named agent's next turn) takes two rows. In an inbox run a lane belongs to its item.
//
// Edges: a node takes edges from the previous column's nodes in its lane, or from all of them when it has no lane or none
// share it. That yields chains, fan-outs, fan-ins and per-item pipelines. Many nodes taking edges from all of a many-node column
// meet at one join point instead of drawing every pair. An inbox run has an Inbox node in column 0 with an edge to each item's
// first node, and shows the newest items only.

export const NODE_W = 216, NODE_H = 68, COL_GAP = 88, ROW_GAP = 12;
export const INBOX = "\u0000inbox";
export const ITEMS_SHOWN = 30;
const JOIN = "\u0000join:";

export type LayoutNode = { key: string; seq: number; phase?: string; lane?: string; item?: string };
export type LayoutItem = { id: string };
export type Placed = { key: string; x: number; y: number; column: number };
// from and to are node keys, INBOX, or a join point's key. The points are the source's right edge and the target's left edge.
export type GraphEdge = { from: string; to: string; x1: number; y1: number; x2: number; y2: number };
export type Layout = {
  nodes: Placed[]; edges: GraphEdge[]; inbox?: Placed;
  bounds: { x: number; y: number; width: number; height: number };
  // Items the window leaves out (older than the newest shown), so the graph can offer "Show earlier".
  earlier: number;
};

// items: the inbox run's items, newest first, as workflow2.status gives them; shown: how many of the newest to draw.
export function layoutGraph(all: readonly LayoutNode[], inbox?: { items: readonly LayoutItem[]; shown?: number }): Layout {
  const sorted = [...all].sort((a, b) => a.seq - b.seq);
  let earlier = 0, nodes = sorted;
  if (inbox) {
    const shown = new Set(inbox.items.slice(0, inbox.shown ?? ITEMS_SHOWN).map(item => item.id));
    const left = new Set([...inbox.items.map(item => item.id), ...sorted.flatMap(node => node.item ? [node.item] : [])].filter(id => !shown.has(id)));
    earlier = left.size;
    nodes = sorted.filter(node => !node.item || shown.has(node.item));
  }
  // An item's lane is its own: two items with one key (a PR pushed twice) are two chains, never one lane with crossed edges.
  nodes = nodes.map(node => node.item && node.lane ? { ...node, lane: `${node.item}\u0000${node.lane}` } : node);

  // Columns in order of first appearance; the inbox, when there is one, is column 0.
  const phases = [...new Set(nodes.map(node => node.phase ?? ""))];
  const base = inbox ? 1 : 0;
  const columnOf = new Map(phases.map((phase, index) => [phase, index + base]));
  const columns: LayoutNode[][] = phases.map(() => []);
  for (const node of nodes) columns[columnOf.get(node.phase ?? "")! - base].push(node);

  // Columns that share a lane form one group (union-find by lane), and a group numbers its lanes' rows together.
  const parent = columns.map((_, index) => index);
  const find = (i: number): number => parent[i] === i ? i : (parent[i] = find(parent[i]));
  const laneColumn = new Map<string, number>();
  columns.forEach((column, index) => {
    for (const node of column) {
      if (!node.lane) continue;
      const seen = laneColumn.get(node.lane);
      if (seen === undefined) laneColumn.set(node.lane, index); else parent[find(index)] = find(seen);
    }
  });
  // A lane is as tall as its most nodes in any one column.
  const height = new Map<string, number>();
  for (const column of columns) {
    const counts = new Map<string, number>();
    for (const node of column) if (node.lane) counts.set(node.lane, (counts.get(node.lane) ?? 0) + 1);
    for (const [lane, n] of counts) height.set(lane, Math.max(height.get(lane) ?? 0, n));
  }
  const laneRow = new Map<string, number>(), groupSpan = new Map<number, number>();
  for (const node of nodes) {
    if (!node.lane || laneRow.has(node.lane)) continue;
    const group = find(columnOf.get(node.phase ?? "")! - base), at = groupSpan.get(group) ?? 0;
    laneRow.set(node.lane, at);
    groupSpan.set(group, at + height.get(node.lane)!);
  }

  const pitch = NODE_H + ROW_GAP;
  const placed = new Map<string, Placed>();
  columns.forEach((column, index) => {
    const x = (index + base) * (NODE_W + COL_GAP), span = groupSpan.get(find(index)) ?? 0;
    const laneless = column.filter(node => !node.lane);
    // Rows are centred on 0: the group's laned rows, then this column's lane-less nodes below them. Only the laned rows count
    // for the centre, so every column of a group puts a lane on the same line.
    const top = -(span || laneless.length) / 2;
    const used = new Map<string, number>();
    for (const node of column) {
      let row: number;
      if (node.lane) {
        const k = used.get(node.lane) ?? 0;
        used.set(node.lane, k + 1);
        row = laneRow.get(node.lane)! + k;
      } else row = span + laneless.indexOf(node);
      placed.set(node.key, { key: node.key, x, y: (top + row) * pitch + ROW_GAP / 2, column: index + base });
    }
  });
  const inboxNode = inbox ? { key: INBOX, x: 0, y: -NODE_H / 2, column: 0 } : undefined;

  const edges: GraphEdge[] = [];
  const mid = (p: Placed) => p.y + NODE_H / 2;
  const link = (from: Placed, to: Placed) => edges.push({ from: from.key, to: to.key, x1: from.x + NODE_W, y1: mid(from), x2: to.x, y2: mid(to) });
  // Each item's first node: its edge comes from the Inbox alone.
  const firsts = new Set<string>();
  if (inboxNode) {
    const seen = new Set<string>();
    for (const node of nodes) if (node.item && !seen.has(node.item)) { seen.add(node.item); firsts.add(node.key); link(inboxNode, placed.get(node.key)!); }
  }
  columns.forEach((column, index) => {
    if (index === 0) return;
    const previous = columns[index - 1];
    const lanes = new Map<string, LayoutNode[]>();
    for (const node of previous) if (node.lane) lanes.set(node.lane, [...lanes.get(node.lane) ?? [], node]);
    const toAll: LayoutNode[] = [];
    for (const node of column) {
      if (firsts.has(node.key)) continue;
      const own = node.lane ? lanes.get(node.lane) : undefined;
      if (own) for (const from of own) link(placed.get(from.key)!, placed.get(node.key)!);
      else toAll.push(node);
    }
    if (!toAll.length) return;
    if (toAll.length === 1 || previous.length === 1) {
      for (const to of toAll) for (const from of previous) link(placed.get(from.key)!, placed.get(to.key)!);
      return;
    }
    // Many to many: every pair meets at one point in the gap, level with the middle of the nodes it feeds.
    const targets = toAll.map(node => placed.get(node.key)!);
    const y = (Math.min(...targets.map(mid)) + Math.max(...targets.map(mid))) / 2;
    const join = JOIN + index, x = targets[0].x - COL_GAP / 2;
    for (const from of previous.map(node => placed.get(node.key)!)) edges.push({ from: from.key, to: join, x1: from.x + NODE_W, y1: mid(from), x2: x, y2: y });
    for (const to of targets) edges.push({ from: join, to: to.key, x1: x, y1: y, x2: to.x, y2: mid(to) });
  });

  const every = [...placed.values(), ...inboxNode ? [inboxNode] : []];
  const minX = Math.min(0, ...every.map(p => p.x)), minY = Math.min(0, ...every.map(p => p.y));
  const maxX = Math.max(0, ...every.map(p => p.x + NODE_W)), maxY = Math.max(0, ...every.map(p => p.y + NODE_H));
  return { nodes: [...placed.values()], edges, inbox: inboxNode, bounds: { x: minX, y: minY, width: maxX - minX, height: maxY - minY }, earlier };
}

// The scale and offset that fit a box of bounds into a viewport with a margin, never zoomed in past 1.
export function fitView(bounds: Layout["bounds"], viewport: { width: number; height: number }, margin = 48): { scale: number; x: number; y: number } {
  const scale = Math.min(1, Math.max(MIN_SCALE, Math.min((viewport.width - 2 * margin) / Math.max(1, bounds.width), (viewport.height - 2 * margin) / Math.max(1, bounds.height))));
  return { scale, x: (viewport.width - bounds.width * scale) / 2 - bounds.x * scale, y: (viewport.height - bounds.height * scale) / 2 - bounds.y * scale };
}
export const MIN_SCALE = 0.05, MAX_SCALE = 2;

// The view at a scale that shows the nodes in focus (cards at their top-left points): on each axis their box is centred when it
// fits, else a card starts a margin in, the one whose window shows the most focus cards whole (the lowest, then rightmost, of
// equals: the newest work). Then the graph is pulled in to fill the viewport where it is bigger, so no empty band shows past its
// edge, or centred where it is smaller.
export function focusView(bounds: Layout["bounds"], focus: readonly { x: number; y: number }[], viewport: { width: number; height: number }, scale: number, margin: number): { scale: number; x: number; y: number } {
  const box = { x: Math.min(...focus.map(p => p.x)), y: Math.min(...focus.map(p => p.y)), right: Math.max(...focus.map(p => p.x + NODE_W)), bottom: Math.max(...focus.map(p => p.y + NODE_H)) };
  const at = (from: number, to: number, first: number, room: number) => (to - from) * scale <= room - 2 * margin ? (room - (from + to) * scale) / 2 : margin - first * scale;
  const shows = (v: { x: number; y: number }, p: { x: number; y: number }) => v.x + p.x * scale >= 0 && v.x + (p.x + NODE_W) * scale <= viewport.width && v.y + p.y * scale >= 0 && v.y + (p.y + NODE_H) * scale <= viewport.height;
  let best = { x: 0, y: 0 }, most = -1, lead = focus[0];
  for (const card of focus) {
    const view = { x: at(box.x, box.right, card.x, viewport.width), y: at(box.y, box.bottom, card.y, viewport.height) };
    const count = focus.filter(p => shows(view, p)).length;
    if (count > most || (count === most && (card.y > lead.y || (card.y === lead.y && card.x > lead.x)))) { best = view; most = count; lead = card; }
  }
  const pull = (offset: number, start: number, size: number, room: number) => size * scale <= room - 2 * margin
    ? (room - size * scale) / 2 - start * scale : Math.min(margin - start * scale, Math.max(room - margin - (start + size) * scale, offset));
  return { scale, x: pull(best.x, bounds.x, bounds.width, viewport.width), y: pull(best.y, bounds.y, bounds.height, viewport.height) };
}

// Zooms by factor about a point of the viewport, keeping that point still.
export function zoomAt(view: { scale: number; x: number; y: number }, factor: number, at: { x: number; y: number }): { scale: number; x: number; y: number } {
  const scale = Math.min(MAX_SCALE, Math.max(MIN_SCALE, view.scale * factor)), k = scale / view.scale;
  return { scale, x: at.x - (at.x - view.x) * k, y: at.y - (at.y - view.y) * k };
}
