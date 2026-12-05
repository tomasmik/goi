const test = require("node:test");
const assert = require("node:assert/strict");

const playerFolder = require("../player/player-folder.js");

test("matches subtitle files to their video, Japanese first", function () {
  const subtitles = ["Show 10.ja.srt", "Show 1.en.srt", "Show 1.srt", "Show 1.ja.ass", "Show 1 extra.srt"]
    .map(function (name) { return { name }; });
  assert.deepEqual(
    playerFolder.sidecarsFor("Show 1.mkv", subtitles).map(function (item) { return item.name; }),
    ["Show 1.ja.ass", "Show 1.en.srt", "Show 1.srt"]
  );
});
