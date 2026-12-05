(function (root, factory) {
  const api = factory();
  root.GoiExtension = root.GoiExtension || {};
  root.GoiExtension.playerFolder = api;
  if (typeof module !== "undefined" && module.exports) {
    module.exports = api;
  }
})(globalThis, function () {
  "use strict";

  const collator = new Intl.Collator(undefined, { numeric: true, sensitivity: "base" });

  function isVideoName(name) {
    return /\.(?:mp4|m4v|webm|mkv|mov|ogv|avi)$/iu.test(String(name));
  }

  function isSubtitleName(name) {
    return /\.(?:srt|vtt|ass|ssa)$/iu.test(String(name));
  }

  function stem(name) {
    return String(name).replace(/\.[^.]*$/u, "");
  }

  function sortByName(items) {
    return items.slice().sort(function (left, right) {
      return collator.compare(left.name, right.name);
    });
  }

  function sidecarsFor(videoName, subtitles) {
    const base = stem(videoName).toLocaleLowerCase();
    const suffix = function (item) { return stem(item.name).slice(base.length); };
    const japanese = function (item) {
      return /\.(?:ja|jp|jpn|japanese)(?:\.|$)/iu.test(suffix(item)) ? 0 : 1;
    };
    return sortByName(subtitles.filter(function (item) {
      const name = stem(item.name).toLocaleLowerCase();
      return name === base || name.startsWith(base + ".");
    })).sort(function (left, right) {
      return japanese(left) - japanese(right);
    });
  }

  function resumeIndex(states) {
    let latest = -1;
    states.forEach(function (state, index) {
      if (state.updatedAt && (latest < 0 || state.updatedAt > states[latest].updatedAt)) {
        latest = index;
      }
    });
    if (latest < 0) {
      return 0;
    }
    return states[latest].watched ? Math.min(latest + 1, states.length - 1) : latest;
  }

  return { isVideoName, isSubtitleName, sortByName, sidecarsFor, resumeIndex };
});
