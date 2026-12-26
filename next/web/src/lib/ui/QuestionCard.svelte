<script lang="ts">
  import { hue } from "../identity.ts";
  import { questionPlan } from "../questions.ts";
  import type { Question } from "../contract.gen.ts";
  import Avatar from "./Avatar.svelte";
  import Markdown from "./Markdown.svelte";
  import QuestionAnswer from "./QuestionAnswer.svelte";
  // A question in the feed, on the Requests page or in the session's DM. While it waits it reads as a request card with the attention
  // edge, and the answer box takes the place of Approve. Answered, it is one muted line, as a decided request is.
  let { question, name, root = false, operate, dm, feed = false }: { question: Question; name: string; root?: boolean; operate: boolean; dm?: string; feed?: boolean } = $props();
</script>
{#if question.state === "pending"}
  <article class="card" class:feed>
    <p class="top"><Avatar kind="session" {name} {root} size={24} /><strong class:root style:--hue={hue(name)}>{name}</strong><span>asks</span></p>
    <div class="text"><Markdown rhythm="thread" text={question.text} /></div>
    {#if question.meanwhile}<p class="why plan">{questionPlan(question)}</p>{/if}
    {#if operate}<QuestionAnswer id={question.id} {name} {dm} />{:else}<p class="why">Answer from a device that can post.</p>{/if}
  </article>
{:else if feed}
  <div class="settled">
    <p class="top"><Avatar kind="session" {name} {root} size={24} /><strong class:root style:--hue={hue(name)}>{name}</strong><span>asked</span></p>
    <div class="text"><Markdown rhythm="thread" text={question.text} /></div>
    <p class="answer"><span>{question.answer ? "You answered" : "No longer waiting"}</span>{#if question.answer}{" "}{question.answer}{/if}</p>
  </div>
{:else}
  <p class="decided"><span class="line">{name} asked {question.text}</span>{#if question.answer}<span class="line">You answered {question.answer}</span>{/if}</p>
{/if}
<style>
  .card { display: grid; gap: 6px; max-width: 620px; margin: 8px 16px; padding: 12px 16px 12px 15px; border: 1px solid var(--line); border-left: 2px solid var(--attention-fill); border-radius: 12px; background: var(--raised); font-size: 14px; }
  p { margin: 0; }
  .top { display: flex; align-items: center; gap: 8px; min-width: 0; color: var(--muted); }
  strong { font-weight: 600; color: oklch(var(--id-name) var(--hue)); overflow-wrap: anywhere; }
  strong.root { color: var(--text); }
  .text { min-width: 0; overflow-wrap: anywhere; }
  .why { color: var(--muted); font-size: 12.5px; }
  .plan { min-width: 0; overflow-wrap: anywhere; }
  .decided { display: grid; padding: 8px 16px; color: var(--muted); font-size: 13px; }
  .line { min-width: 0; overflow: hidden; text-overflow: ellipsis; white-space: nowrap; }
  /* In the feed it is part of the conversation: it lines up with the posts and keeps its whole text once answered. */
  .settled { display: grid; gap: 6px; max-width: 620px; margin: 8px 16px 8px var(--gutter); font-size: 14px; }
  .card.feed { margin-left: var(--gutter); }
  .answer { white-space: pre-wrap; overflow-wrap: anywhere; }
  .answer span { color: var(--muted); }
  @media (max-width: 640px) { .card { max-width: none; } .card.feed, .settled { margin-left: 16px; } }
</style>
