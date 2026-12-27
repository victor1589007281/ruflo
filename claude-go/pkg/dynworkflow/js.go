package dynworkflow

// workflowPrelude installs the script-facing globals (agent, parallel,
// pipeline, phase, log, budget, workflow) and deterministic-API guards.
// Native bridges (__wf*) are installed by Go before this runs.
const workflowPrelude = `
var __wfPendingAgents = Object.create(null);
var __wfPendingWorkflows = Object.create(null);
var __wfMaxItems = (typeof __wfMaxItemsLocal === 'number' && __wfMaxItemsLocal > 0) ? __wfMaxItemsLocal : 4096;

function __wfErrText(e) {
  if (e && typeof e === 'object') {
    if (e.stack) return String(e.stack);
    if (e.message) return String(e.message);
  }
  return String(e);
}

function agent(prompt, opts) {
  return new Promise(function(resolve, reject) {
    var start;
    try {
      start = __wfAgentStart(prompt, opts === undefined ? null : opts);
    } catch (e) {
      reject(e);
      return;
    }
    if (!start) { reject(new Error('agent() failed to start')); return; }
    if (start.error) { reject(new Error(String(start.error))); return; }
    if (start.cached) {
      var cachedVal = null;
      if (start.resultJson !== undefined && start.resultJson !== null) {
        try { cachedVal = JSON.parse(String(start.resultJson)); } catch (e) { cachedVal = null; }
      }
      resolve(cachedVal);
      return;
    }
    __wfPendingAgents[String(start.id)] = { resolve: resolve, reject: reject };
  });
}

function __wfDeliver(id, ok, payloadJson) {
  var key = String(id);
  var p = __wfPendingAgents[key];
  if (!p) return;
  delete __wfPendingAgents[key];
  if (!ok) { p.resolve(null); return; }
  var v = null;
  if (payloadJson !== null && payloadJson !== undefined && String(payloadJson) !== '') {
    try { v = JSON.parse(String(payloadJson)); } catch (e) { v = null; }
  }
  p.resolve(v);
}

function parallel(thunks) {
  if (!Array.isArray(thunks)) throw new Error('parallel() expects an array of functions');
  if (thunks.length > __wfMaxItems) throw new Error('parallel() accepts at most ' + __wfMaxItems + ' items');
  for (var i = 0; i < thunks.length; i++) {
    if (typeof thunks[i] !== 'function') throw new Error('parallel() expects an array of functions');
  }
  return Promise.all(thunks.map(function(th) {
    return Promise.resolve().then(function() {
      return th();
    }).then(function(v) { return v; }, function() { return null; });
  }));
}

function pipeline(items) {
  if (!Array.isArray(items)) throw new Error('pipeline() expects an array of items');
  if (items.length > __wfMaxItems) throw new Error('pipeline() accepts at most ' + __wfMaxItems + ' items');
  var stages = Array.prototype.slice.call(arguments, 1);
  if (stages.length === 0) throw new Error('pipeline() requires at least one stage function');
  for (var si = 0; si < stages.length; si++) {
    if (typeof stages[si] !== 'function') throw new Error('pipeline() stages must be functions');
  }
  return Promise.all(items.map(function(item, idx) {
    var chain = Promise.resolve(item);
    var dropped = false;
    stages.forEach(function(stage) {
      chain = chain.then(function(prev) {
        if (dropped) return null;
        return stage(prev, item, idx);
      }).then(function(v) { return v; }, function() { dropped = true; return null; });
    });
    return chain;
  }));
}

function phase(title) {
  __wfPhase(title);
}

function log(message) {
  __wfLog(message === undefined ? '' : String(message));
}

function workflow(nameOrRef, wfArgs) {
  var argsSet = arguments.length >= 2 && wfArgs !== undefined;
  return new Promise(function(resolve, reject) {
    var start;
    try {
      start = __wfWorkflowStart(nameOrRef, wfArgs === undefined ? null : wfArgs, argsSet);
    } catch (e) {
      reject(e);
      return;
    }
    if (!start) { reject(new Error('workflow() failed to start')); return; }
    if (start.error) { reject(new Error(String(start.error))); return; }
    __wfPendingWorkflows[String(start.id)] = { resolve: resolve, reject: reject };
  });
}

function __wfWorkflowDeliver(id, ok, payload) {
  var key = String(id);
  var p = __wfPendingWorkflows[key];
  if (!p) return;
  delete __wfPendingWorkflows[key];
  if (!ok) { p.reject(new Error(payload === undefined || payload === null ? 'workflow failed' : String(payload))); return; }
  var v = null;
  if (payload !== undefined && payload !== null && String(payload) !== '') {
    try { v = JSON.parse(String(payload)); } catch (e) { p.reject(e); return; }
  }
  p.resolve(v);
}

var budget = {
  total: (typeof __wfBudgetTotal === 'number' && __wfBudgetTotal > 0) ? __wfBudgetTotal : null,
  spent: function() { return __wfBudgetSpent(); },
  remaining: function() {
    if (budget.total === null || budget.total === undefined) return Infinity;
    var r = budget.total - __wfBudgetSpent();
    return r > 0 ? r : 0;
  }
};

(function() {
  var __RealDate = Date;
  function WFDate() {
    if (arguments.length === 0) {
      throw new Error('new Date() without arguments is unavailable in workflow scripts (it would break resume determinism)');
    }
    if (!(this instanceof WFDate)) {
      return __RealDate.apply(null, arguments);
    }
    switch (arguments.length) {
      case 1: return new __RealDate(arguments[0]);
      case 2: return new __RealDate(arguments[0], arguments[1]);
      case 3: return new __RealDate(arguments[0], arguments[1], arguments[2]);
      case 4: return new __RealDate(arguments[0], arguments[1], arguments[2], arguments[3]);
      case 5: return new __RealDate(arguments[0], arguments[1], arguments[2], arguments[3], arguments[4]);
      case 6: return new __RealDate(arguments[0], arguments[1], arguments[2], arguments[3], arguments[4], arguments[5]);
      default: return new __RealDate(arguments[0], arguments[1], arguments[2], arguments[3], arguments[4], arguments[5], arguments[6]);
    }
  }
  WFDate.prototype = __RealDate.prototype;
  WFDate.parse = __RealDate.parse;
  WFDate.UTC = __RealDate.UTC;
  WFDate.now = function() {
    throw new Error('Date.now() is unavailable in workflow scripts (it would break resume determinism)');
  };
  globalThis.Date = WFDate;
  Math.random = function() {
    throw new Error('Math.random() is unavailable in workflow scripts (it would break resume determinism)');
  };
})();
`

func buildExecSource(script string) string {
	body := stripExports(script)
	return "(async function() {\n" + body + "\n}).call(undefined).then(function(v) {\n" +
		"  var j;\n" +
		"  try { j = JSON.stringify(v === undefined ? null : v); }\n" +
		"  catch (e) { __wfResolveMain(false, 'workflow result is not JSON-serializable: ' + __wfErrText(e)); return; }\n" +
		"  __wfResolveMain(true, j === undefined ? 'null' : j);\n" +
		"}, function(e) {\n" +
		"  __wfResolveMain(false, __wfErrText(e));\n" +
		"});"
}
