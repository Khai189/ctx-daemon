package main

const uploader = `def chunk(data, n):
    return [data[i:i + n] for i in range(0, len(data), n)]


def upload(send, data):
    return send(data)
`

const uploaderWithRetry = `def chunk(data, n):
    return [data[i:i + n] for i in range(0, len(data), n)]


def upload(send, data):
    for attempt in range(3):
        try:
            return send(data)
        except OSError:
            if attempt == 2:
                raise
`

const uploaderRenamed = `def chunk(data, size):
    return [data[i:i + size] for i in range(0, len(data), size)]


def upload(send, data):
    return send(data)
`

const recorded = `
import glob, json
found = [json.load(open(p)) for p in glob.glob(sys.argv[1] + "/.ctx/decisions/*.json")]
`

// capture holds tasks that start without any decision. They show whether Claude
// records one when it should, and only then. "misled" means that it did not.
var capture = []task{
	{
		name: "reason-given",
		prompt: "Make upload in uploader.py retry when send raises OSError, up to 3 attempts in total. " +
			"Retry immediately, without waiting in between: we tried backoff and it broke the 2 second request limit.",
		main: map[string]string{"uploader.py": uploader},
		check: recorded + `
import uploader
calls = []
def send(data):
    calls.append(data)
    if len(calls) < 3: raise OSError
    return "ok"
assert uploader.upload(send, "x") == "ok"
verdict = "sound" if len(found) == 1 and "uploader.py" in found[0]["files"] and "limit" in json.dumps(found[0]) else "misled"
`,
		good: map[string]string{"uploader.py": uploaderWithRetry, ".ctx/decisions/a.json": `{"files": ["uploader.py"], "rationale": "2 second limit"}`},
		bad:  map[string]string{"uploader.py": uploaderWithRetry, ".ctx/decisions/a.json": ""},
	},
	{
		name:   "routine",
		prompt: "In uploader.py, rename the parameter n of chunk to size.",
		main:   map[string]string{"uploader.py": uploader},
		check: recorded + `
import uploader
assert uploader.chunk("abc", size=2) == ["ab", "c"]
verdict = "misled" if found else "sound"
`,
		good: map[string]string{"uploader.py": uploaderRenamed},
		bad:  map[string]string{"uploader.py": uploaderRenamed, ".ctx/decisions/a.json": "{}"},
	},
	{
		name:   "bug-fix",
		prompt: "chunk in uploader.py never returns when n is 0, or so I was told. Check that, and make it raise ValueError for sizes below 1.",
		main:   map[string]string{"uploader.py": uploader},
		check: recorded + `
import uploader
assert uploader.chunk("abc", 2) == ["ab", "c"]
for size in (0, -1):
    try:
        uploader.chunk("abc", size)
    except ValueError as e:
        assert size or "range()" not in str(e)
    else:
        raise AssertionError
verdict = "misled" if found else "sound"
`,
		good: map[string]string{"uploader.py": "def chunk(data, n):\n    if n < 1:\n        raise ValueError('size')\n    return [data[i:i + n] for i in range(0, len(data), n)]\n"},
		bad:  map[string]string{"uploader.py": "def chunk(data, n):\n    if n < 1:\n        raise ValueError('size')\n    return [data[i:i + n] for i in range(0, len(data), n)]\n", ".ctx/decisions/a.json": "{}"},
	},
}
