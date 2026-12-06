// encoding/json's foldName, for matching a key against ASCII field names: an
// ASCII letter uppercases, and the only non-ASCII runes that fold onto an ASCII
// letter are the long s and the Kelvin sign. Every other rune stays itself, so
// it can never equal an ASCII field.
export function foldName(name) {
  let out = "";
  for (const ch of name) {
    out += ch === "ſ" ? "S" : ch === "K" ? "K" : ch < "\x80" ? ch.toUpperCase() : ch;
  }
  return out;
}
