// af viewer front end. Plain JavaScript ES modules, no framework, no build
// step. This entry module wires the page together; the code lives in js/:
//   core.js      state, fetching, formatting, DOM helpers, tab registry
//   view.js      header, banner, tab bar, toolbar, legend
//   detail.js    selection and the detail panel
//   runs.js      run tree, groups list, loading a run, live polling
//   grid.js      a fork group as a grid of runs
//   tabs.js      imports each tab module (timeline.js, context.js, ...)
//   write.js     write mode: new runs, the running job, settings
//   forkform.js  write mode: fork a run from one of its calls
//   modes.js     the modes (Work, Inspect, Experiment), mode bar, goal list
//   work.js      Work: a goal's chat, brief, now, board and answer
//   navigator.js Inspect's navigator: the goal over time, or its board
//   experiment.js Experiment's header, its map, its Compare face and the
//                workspace of a new experiment (grid.js draws the branches)
//   agent.js     window.af: the API for scripts and AI agents (read and point)
//
// Everything the page shows comes from model output and file contents, so it
// is untrusted: it is only ever placed with textContent or text nodes, never
// parsed as HTML.
import './js/tabs.js';
import { $, S, TABS, tabById, readHash, hasToken, showNoToken, tokenReady, claimFailed } from './js/core.js';
import { renderTabs, renderActiveTab, renderToolbar, renderLegend } from './js/view.js';
import { select, renderDetail } from './js/detail.js';
import { loadRuns, loadGroups, selectRun, applyHash } from './js/runs.js';
import { openGroup } from './js/grid.js';
import { initWrite } from './js/write.js';
import { layout, loadGoals, workForTab } from './js/modes.js';
import './js/navigator.js';
import './js/agent.js';

// Clicks in the views area go to the tab on show.
$('#views').addEventListener('click', (e) => {
  const t = tabById(S.tab);
  if (t.onClick) t.onClick(e);
});

document.addEventListener('keydown', (e) => {
  if (e.altKey || e.ctrlKey || e.metaKey) return;
  if (e.key === 'Escape') {
    if (S.sel) { select(null); e.preventDefault(); }
    return;
  }
  const t = tabById(S.tab);
  if (S.detail && t.onKey) t.onKey(e);
});

// The address changes on back and forward, on links and when window.af
// moves the page; applyHash (runs.js) makes the page match it, rewriting
// history entries but never adding them. core.js handles a pasted key or
// claim code first and keeps them out of history.

let resizeTimer = 0;
window.addEventListener('resize', () => {
  clearTimeout(resizeTimer);
  resizeTimer = setTimeout(() => {
    for (const t of TABS) if (t.relayout) S.dirty.add(t.id);
    if (tabById(S.tab).relayout) renderActiveTab(true);
  }, 150);
});

async function start() {
  await tokenReady;
  if (!hasToken()) { showNoToken(claimFailed() ? 'claim' : false); return; }
  const { mode, goal, run, tab, group, fork, params } = readHash();
  // An old address for the Board or the Chat tab opens that goal in Work.
  const workTab = mode !== 'work' && !group && (tab === 'board' || tab === 'chat') ? tab : null;
  if (tab && !workTab && TABS.some((t) => t.id === tab)) S.tab = tab;
  for (const t of TABS) if (t.fromHash) t.fromHash(params);
  renderTabs();
  renderToolbar();
  renderLegend();
  renderDetail();
  window.addEventListener('hashchange', applyHash);
  S.mode = workTab ? 'work' : mode;
  if (workTab) {
    layout();
    workForTab(workTab, params, run);
  } else if (mode === 'work') {
    S.goal = goal;
    if (S.readWork && goal) S.readWork(goal, params);
    layout();
  } else if (fork) {
    // A new experiment being set up: its form opens again.
    layout();
    S.openNewExp(run, fork);
  } else if (group) {
    S.runId = run || null;
    openGroup(group);
  } else {
    layout();
    if (run) selectRun(run);
  }
  loadGoals();
  loadRuns();
  setInterval(() => { loadRuns(); loadGoals(); if (S.nav === 'groups') loadGroups(); }, 4000);
  initWrite();
}
start();
