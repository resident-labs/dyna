import { test } from "node:test";
import assert from "node:assert/strict";
import { COL_GAP, INBOX, ITEMS_SHOWN, NODE_H, NODE_W, ROW_GAP, fitView, focusView, layoutGraph, zoomAt, type LayoutNode } from "./graph-layout.ts";

let seq = 0;
const node = (key: string, phase?: string, lane?: string, item?: string): LayoutNode => ({ key, seq: ++seq, phase, lane, item });
const pairs = (layout: ReturnType<typeof layoutGraph>) => layout.edges.map(edge => `${edge.from}>${edge.to}`).sort();
const at = (layout: ReturnType<typeof layoutGraph>) => new Map(layout.nodes.map(p => [p.key, p]));
const pitch = NODE_H + ROW_GAP;

test("phases are columns in the order they first ran, and a chain links each node to the one before", () => {
  const layout = layoutGraph([node("plan", "Plan"), node("build", "Build"), node("check", "Check")]);
  assert.deepEqual(layout.nodes.map(p => [p.key, p.column]), [["plan", 0], ["build", 1], ["check", 2]]);
  assert.deepEqual(pairs(layout), ["build>check", "plan>build"]);
  const p = at(layout);
  assert.equal(p.get("build")!.x, NODE_W + COL_GAP);
  // A lone node sits centred on the middle line.
  assert.equal(p.get("plan")!.y + NODE_H / 2, 0);
});

test("a phase that comes back later stays in its first column", () => {
  const layout = layoutGraph([node("a", "Read"), node("b", "Write"), node("c", "Read")]);
  assert.deepEqual(layout.nodes.map(p => [p.key, p.column]), [["a", 0], ["c", 0], ["b", 1]]);
});

test("lane-less nodes fan out from one node and fan back into the next", () => {
  const layout = layoutGraph([node("survey", "Survey"), ...[1, 2, 3].map(i => node(`r${i}`, "Review")), node("sum", "Sum")]);
  assert.deepEqual(pairs(layout), ["r1>sum", "r2>sum", "r3>sum", "survey>r1", "survey>r2", "survey>r3"]);
  // The three reviews stack, centred on the middle line, in the order they started.
  const ys = ["r1", "r2", "r3"].map(key => at(layout).get(key)!.y);
  assert.deepEqual(ys, [-1.5 * pitch + ROW_GAP / 2, -0.5 * pitch + ROW_GAP / 2, 0.5 * pitch + ROW_GAP / 2]);
});

test("a laned pipeline keeps each lane on its own row and links only within it", () => {
  const nodes = [node("a1", "Build", "a"), node("b1", "Build", "b"), node("a2", "Check", "a"), node("c1", "Build", "c"), node("b2", "Check", "b")];
  const layout = layoutGraph(nodes), p = at(layout);
  assert.deepEqual(pairs(layout), ["a1>a2", "b1>b2"]);
  // Check holds only a and b so far, yet each sits level with its Build node, since the columns share their lanes.
  assert.equal(p.get("a2")!.y, p.get("a1")!.y);
  assert.equal(p.get("b2")!.y, p.get("b1")!.y);
  assert.equal(p.get("c1")!.y - p.get("a1")!.y, 2 * pitch);
});

test("a node whose lane the previous column lacks takes edges from all of it", () => {
  const layout = layoutGraph([node("x", "One", "x"), node("y", "One", "y"), node("z", "Two", "z")]);
  assert.deepEqual(pairs(layout), ["x>z", "y>z"]);
});

test("columns with unrelated lanes centre on their own", () => {
  const layout = layoutGraph([node("a", "Areas", "area-1"), node("b", "Areas", "area-2"), node("c", "Fix", "fix-1"), node("d", "Fix", "fix-2"), node("e", "Fix", "fix-3")]);
  const p = at(layout);
  const centre = (keys: string[]) => (Math.min(...keys.map(k => p.get(k)!.y)) + Math.max(...keys.map(k => p.get(k)!.y)) + NODE_H) / 2;
  assert.equal(centre(["a", "b"]), 0);
  assert.equal(centre(["c", "d", "e"]), 0);
});

test("a lane with two nodes in one column takes two rows, and the next column links from both", () => {
  const layout = layoutGraph([node("a1", "Try", "a"), node("a1b", "Try", "a"), node("b1", "Try", "b"), node("a2", "Ship", "a")]);
  const p = at(layout);
  assert.equal(p.get("a1b")!.y - p.get("a1")!.y, pitch);
  assert.equal(p.get("b1")!.y - p.get("a1")!.y, 2 * pitch);
  assert.deepEqual(pairs(layout), ["a1>a2", "a1b>a2"]);
});

test("many nodes taking edges from all of a many-node column meet at one join point", () => {
  const layout = layoutGraph([...[1, 2, 3].map(i => node(`a${i}`, "A")), ...[1, 2, 3, 4].map(i => node(`b${i}`, "B"))]);
  // 3 + 4 edges through the join, not 12.
  assert.equal(layout.edges.length, 7);
  const join = layout.edges.find(edge => edge.from === "a1")!;
  assert.equal(join.x2, NODE_W + COL_GAP / 2);
  assert.ok(layout.edges.filter(edge => edge.to.startsWith("b")).every(edge => edge.from === join.to));
});

test("an inbox run starts each item's chain at the Inbox and shows the newest items only", () => {
  const items = Array.from({ length: ITEMS_SHOWN + 5 }, (_, i) => ({ id: `wi_${ITEMS_SHOWN + 4 - i}` })); // newest first
  const nodes: LayoutNode[] = [node("fetch", "Setup")];
  for (let i = 0; i < ITEMS_SHOWN + 5; i++) nodes.push(node(`review-${i}`, "Review", `pr-${i}`, `wi_${i}`), node(`post-${i}`, "Post", `pr-${i}`, `wi_${i}`));
  const layout = layoutGraph(nodes, { items });
  assert.equal(layout.earlier, 5);
  assert.equal(layout.inbox?.column, 0);
  assert.deepEqual(layout.nodes.find(p => p.key === "fetch")?.column, 1);
  assert.equal(layout.nodes.filter(p => p.key.startsWith("review-")).length, ITEMS_SHOWN);
  assert.ok(!layout.nodes.some(p => p.key === "review-0"));
  const inboxEdges = layout.edges.filter(edge => edge.from === INBOX);
  assert.equal(inboxEdges.length, ITEMS_SHOWN);
  assert.ok(inboxEdges.every(edge => edge.to.startsWith("review-")));
  // The first node of an item takes no edge from the column before it; the rest of its chain follows the lane rule.
  assert.ok(!layout.edges.some(edge => edge.from === "fetch"));
  assert.ok(layout.edges.some(edge => edge.from === "review-34" && edge.to === "post-34"));
  // Show earlier draws more.
  assert.equal(layoutGraph(nodes, { items, shown: ITEMS_SHOWN + 30 }).earlier, 0);
});

test("an inbox run counts items its nodes name but the read did not return as earlier", () => {
  const layout = layoutGraph([node("old", "Review", undefined, "wi_old"), node("new", "Review", undefined, "wi_new")], { items: [{ id: "wi_new" }] });
  assert.equal(layout.earlier, 1);
  assert.deepEqual(layout.nodes.map(p => p.key), ["new"]);
});

test("two items with one key, a PR pushed twice, are two chains on their own rows", () => {
  const layout = layoutGraph([
    node("review-1", "Review", "acme/api#58", "wi_1"), node("review-2", "Review", "acme/api#58", "wi_2"),
    node("fix-1", "Fix", "acme/api#58", "wi_1"), node("fix-2", "Fix", "acme/api#58", "wi_2"),
  ], { items: [{ id: "wi_2" }, { id: "wi_1" }] });
  assert.deepEqual(pairs(layout), [`${INBOX}>review-1`, `${INBOX}>review-2`, "review-1>fix-1", "review-2>fix-2"].sort());
  const placed = at(layout);
  assert.equal(placed.get("review-1")!.y, placed.get("fix-1")!.y);
  assert.equal(placed.get("review-2")!.y, placed.get("fix-2")!.y);
  assert.notEqual(placed.get("review-1")!.y, placed.get("review-2")!.y);
});

test("an empty run has nothing to draw", () => {
  const layout = layoutGraph([]);
  assert.deepEqual([layout.nodes.length, layout.edges.length], [0, 0]);
});

test("a 150-node fan-out and fan-in lays out every node without overlap", () => {
  const nodes: LayoutNode[] = [node("base", "Base")];
  for (let i = 0; i < 40; i++) nodes.push(node(`w3-${i}`, "W3", `w3-${i}`));
  nodes.push(node("integrate", "Integrate"));
  for (let i = 0; i < 4; i++) nodes.push(node(`rev-${i}`, "Review", `area-${i}`));
  for (let i = 0; i < 100; i++) nodes.push(node(`n-${i}`, `P${i % 5}`, `l-${i}`));
  const layout = layoutGraph(nodes);
  assert.equal(layout.nodes.length, nodes.length);
  const spots = new Set(layout.nodes.map(p => `${p.x},${p.y}`));
  assert.equal(spots.size, nodes.length);
  assert.equal(layout.edges.filter(edge => edge.to === "integrate").length, 40);
});

test("fit centres the graph and never zooms in past 1; zoom keeps the pointer's point still", () => {
  const view = fitView({ x: 0, y: -100, width: 400, height: 200 }, { width: 1000, height: 800 });
  assert.equal(view.scale, 1);
  assert.deepEqual([view.x, view.y], [300, 400]);
  const big = fitView({ x: 0, y: -1000, width: 4000, height: 2000 }, { width: 1000, height: 800 }, 0);
  assert.equal(big.scale, 0.25);
  const zoomed = zoomAt({ scale: 1, x: 0, y: 0 }, 2, { x: 100, y: 50 });
  assert.deepEqual(zoomed, { scale: 2, x: -100, y: -50 });
});

test("focus centres the nodes that matter, keeps the graph filling the viewport, and shows the most of them when they do not fit", () => {
  const viewport = { width: 1000, height: 800 }, bounds = { x: 0, y: -2000, width: 3000, height: 4000 };
  // One card in the middle of a big graph is centred.
  const one = focusView(bounds, [{ x: 1500, y: 0 }], viewport, 1, 48);
  assert.deepEqual(one, { scale: 1, x: 500 - 1500 - NODE_W / 2, y: 400 - NODE_H / 2 });
  // A card at the graph's corner: the graph's edge stays a margin in, with no empty band past it.
  const corner = focusView(bounds, [{ x: 3000 - NODE_W, y: 2000 - NODE_H }], viewport, 1, 48);
  assert.deepEqual(corner, { scale: 1, x: 1000 - 48 - 3000, y: 800 - 48 - 2000 });
  // A column taller than the viewport shows its densest stretch: a lone card on top loses to a run of cards below it, and of
  // equal stretches the lowest (the newest) wins. The column stays centred across.
  const column = [{ x: 1000, y: -1000 }, ...Array.from({ length: 12 }, (_, i) => ({ x: 1000, y: i * 80 }))];
  const tall = focusView(bounds, column, viewport, 1, 48);
  assert.deepEqual(tall, { scale: 1, x: 500 - 1000 - NODE_W / 2, y: 48 - 3 * 80 });
  // Cards wider than the viewport: the column with more of them wins over a lone card further up and right.
  const wide = focusView(bounds, [{ x: 200, y: 300 }, { x: 200, y: 380 }, { x: 1600, y: 0 }], { width: 400, height: 800 }, 1, 16);
  assert.equal(wide.x, 16 - 200);
  // A graph smaller than the viewport on an axis is centred on it.
  const small = focusView({ x: 0, y: -100, width: 3000, height: 200 }, [{ x: 2000, y: -34 }], viewport, 1, 48);
  assert.equal(small.y, 400);
});
