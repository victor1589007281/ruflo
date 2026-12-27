package ptc

// preludeJS installs the guest-visible run_code API in terms of native bridges
// (__ptcCall, __ptcStore, __ptcLoad, __ptcConsoleNative, __ptcDeadline,
// __ptcDeadlinePaused, __ptcDone). The prelude is run once per program.
const preludeJS = `
var tools = Object.create(null);

function __ptcErr(e) {
  if (e && typeof e === "object") {
    if (e.message) return String(e.message);
    if (e.stack) return String(e.stack);
  }
  return String(e);
}

function __ptcStringify(value, what) {
  var out;
  try { out = JSON.stringify(value); } catch (e) {
    throw new Error(what + " must be JSON-serializable: " + __ptcErr(e));
  }
  if (typeof out !== "string") {
    throw new Error(what + " must be JSON-serializable");
  }
  return out;
}

function __ptcBind(name) {
  return function(args) {
    if (args === undefined) args = {};
    var payload = __ptcStringify(args, "PTC tool arguments");
    return __ptcCall(name, payload).then(function(raw) {
      return JSON.parse(String(raw));
    });
  };
}

function __ptcDefineTool(name) {
  tools[name] = __ptcBind(name);
}

function store(key, value, desc) {
  if (typeof key !== "string" || key.trim() === "") {
    throw new Error("store: key must be a non-empty string");
  }
  var payload = __ptcStringify(value, "store value");
  var d = (desc === undefined || desc === null) ? "" : String(desc);
  __ptcStore(key, payload, d);
  return true;
}

function load(key) {
  if (typeof key !== "string" || key.trim() === "") {
    throw new Error("load: key must be a non-empty string");
  }
  var raw = __ptcLoad(key);
  if (raw === undefined || raw === null) return undefined;
  return JSON.parse(String(raw));
}

function __ptcFmt(v) {
  if (typeof v === "string") return v;
  if (v === undefined) return "undefined";
  if (v === null) return "null";
  if (typeof v === "object" && v instanceof Error) {
    return String(v.stack || v.message || String(v));
  }
  if (typeof v === "object" || typeof v === "number" || typeof v === "boolean") {
    try {
      var s = JSON.stringify(v);
      if (typeof s === "string") return s;
    } catch (e) {}
  }
  try { return String(v); } catch (e) { return "[unprintable]"; }
}

function __ptcWrite(level, args) {
  var text = Array.prototype.slice.call(args).map(__ptcFmt).join(" ");
  __ptcConsoleNative(level, text);
}

var console = {
  log: function() { __ptcWrite("log", arguments); },
  info: function() { __ptcWrite("info", arguments); },
  warn: function() { __ptcWrite("warn", arguments); },
  error: function() { __ptcWrite("error", arguments); },
  debug: function() { __ptcWrite("debug", arguments); }
};

function readDeadlineAtMs() { return __ptcDeadline(); }
function readDeadlinePaused() { return __ptcDeadlinePaused(); }

function __ptcRun(code) {
  return Promise.resolve().then(function() {
    return (new Function('"use strict"; return (async function(){\n' + code + '\n})();'))();
  }).then(function(value) {
    if (value === undefined) { __ptcDone(true, "null", ""); return; }
    var payload;
    try {
      payload = JSON.stringify(value);
    } catch (e) {
      __ptcDone(false, "", "PTC result is not JSON-serializable: " + __ptcErr(e));
      return;
    }
    if (typeof payload !== "string") payload = "null";
    __ptcDone(true, payload, "");
  }, function(err) {
    __ptcDone(false, "", __ptcErr(err));
  });
}
`
