# Records how Python's str.lower(), str.splitlines() and str.strip() treat random strings, for the
# Go port's differential test (TestMatchesPython in internal/pystr).
#
#   python -I internal/pystr/testdata/gen_python_strings.py > internal/pystr/testdata/python_strings.json
import json, random, sys

ALPHABET = list("aAbBzZ09 _-.@") + [
    "İ", "I", "ı", "i", "Σ", "σ", "ς", "Ο", "Δ", "ΟΔΟΣ", "ß", "ẞ", "Ǆ", "ǅ", "ǆ", "Ω", "Å", "é", "É", "Ñ", "日",
    "̇", "́", "\t", "\n", "\r", "\r\n", "\v", "\f", "\x1c", "\x1d", "\x1e", "\x1f", "\x85", " ",
    " ", " ", "　", "İzmir", "TÜRKİYE", "ACME ", "=",
]
rng = random.Random(11)
cases = ["", "İzmir Lojistik", "ACME TÜRKİYE A.Ş.", "ΟΔΟΣ-1", "a\rb\rc", "a\r\nb\n", " x\x1f "]
seen = set()
for _ in range(6000):
    cases.append("".join(rng.choice(ALPHABET) for _ in range(rng.randint(0, 10))))
out = []
for s in cases:
    if s in seen:
        continue
    seen.add(s)
    out.append({"s": s, "lower": s.lower(), "lines": s.splitlines(), "strip": s.strip()})
json.dump(out, sys.stdout, ensure_ascii=False, indent=0)
