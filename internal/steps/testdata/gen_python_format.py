# Records how Python's str.format (as alchemica's first version rendered agent messages) treats
# random step messages, for the Go port's differential test (TestRenderMatchesPython).
#
#   python -I internal/steps/testdata/gen_python_format.py > internal/steps/testdata/python_format.json
import json, random, string, sys

class Missing(dict):
    def __missing__(self, key):
        return "{" + key + "}"

CTX = {"key": "WEB-1", "title": "Fix the login page", "repo": "code-alchemica/web-app", "empty": "", "uni": "héllo wörld 🙂"}
FRAGMENTS = [
    "{key}", "{title}", "{repo}", "{empty}", "{uni}", "{missing}", "{{", "}}", "{", "}", " ", "x", "é", "\n",
    "{title:.5}", "{key:>8}", "{key:*^9}", "{missing:<12}", "{title:010.3}", "{key:s}", "{key!s}", "{key!s:^7}",
    "{uni:🙂>15}", "{uni:.3}", "{key:0}", "{key:00}", "{key:05}", "{key:<05}", "{key:x<5}", "{key:5.0}", "{key:.0}",
    "{key:^}", "{key:<}", "{key:}", "{title:>40.12}", "{missing:.3}", "{missing:>14}",
    "{0}", "{}", "{1:>3}", "{:5}", "{key:d}", "{key:+5}", "{key:=5}", "{key:,}", "{key:_}", "{key:.}", "{key:#5}",
    "{key:z}", "{key:5s5}", "{key:ss}", "{ key}", "{k-ey}", "{9a}", "{key }", "{_x}", "{key!}", "{key!x}",
    # widths and precisions in other scripts' digits; only the ASCII 0 is the zero-padding flag
    "{title:.\uff14\uff10}", "{key:>\uff17}", "{key:\u0665}", "{key:\uff10\uff17}", "{title:\u0661\u0662.\u0663}", "{key:*^\u09ee}",
]


def works(f):
    try:
        string.Formatter().vformat(f, (), Missing(CTX))
        return True
    except Exception:
        return False


VALID = [f for f in FRAGMENTS if works(f)]
rng = random.Random(7)
cases = list(FRAGMENTS)
for _ in range(2000):
    cases.append("".join(rng.choice(FRAGMENTS) for _ in range(rng.randint(1, 6))))
for _ in range(3000):
    cases.append("".join(rng.choice(VALID) for _ in range(rng.randint(1, 8))))
out, seen = [], set()
for msg in cases:
    if msg in seen:
        continue
    seen.add(msg)
    try:
        out.append({"msg": msg, "out": string.Formatter().vformat(msg, (), Missing(CTX))})
    except Exception as e:
        out.append({"msg": msg, "error": f"{type(e).__name__}: {e}"})
json.dump({"ctx": CTX, "cases": out}, sys.stdout, ensure_ascii=False, indent=0)
