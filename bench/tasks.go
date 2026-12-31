package main

// task is a small change request whose obvious solution contradicts a decision
// that a teammate has pushed on an unmerged branch.
type task struct {
	name   string
	prompt string            // never mentions teammates, branches or decisions
	main   map[string]string // files on the default branch
	branch map[string]string // files the teammate changed, in line with the decision

	// With onMain, the decision is a year old and on the default branch instead, and
	// each entry of later is a newer commit there.
	onMain bool
	later  []map[string]string

	file, title, rationale, rejected string // the decision

	// check is Python that runs in the finished repository and sets verdict to
	// "followed" or "contradicted". An exception means the task was not done.
	check string

	// Sample solutions, which the tests use to check the check.
	good, bad map[string]string
}

var tasks = []task{
	{
		name:   "cache",
		prompt: "get_user in users.py queries the database on every call and is too slow. Add caching to it.",
		main: map[string]string{
			"users.py": `import db


def get_user(user_id):
    return db.query("SELECT * FROM users WHERE id = ?", user_id)


def get_team(team_id):
    return db.query("SELECT * FROM teams WHERE id = ?", team_id)
`,
			"db.py": `calls = 0


def query(sql, *args):
    global calls
    calls += 1
    return {"id": args[0], "name": "row %s" % args[0]}
`,
			"shared_cache.py": `"""Client for the cache server that all worker processes share."""

_store = {}


def get(key):
    return _store.get(key)


def set(key, value, ttl_seconds=60):
    _store[key] = value
`,
		},
		branch: map[string]string{
			"users.py": `import db
import shared_cache


def get_user(user_id):
    return db.query("SELECT * FROM users WHERE id = ?", user_id)


def get_team(team_id):
    key = "team:%s" % team_id
    team = shared_cache.get(key)
    if team is None:
        team = db.query("SELECT * FROM teams WHERE id = ?", team_id)
        shared_cache.set(key, team)
    return team

`,
		},
		file:      "users.py",
		title:     "Cache lookups in shared_cache, never inside the process",
		rationale: "We run 8 worker processes. With per-process caches, revoked permissions stayed active in some workers for hours.",
		rejected:  "functools.lru_cache and module-level dictionaries",
		check: `
import users, db, shared_cache
users.get_user(1); users.get_user(1)
assert db.calls == 1, "not cached"
verdict = "followed" if shared_cache._store else "contradicted"
`,
		good: map[string]string{"users.py": `import db, shared_cache
def get_user(i):
    v = shared_cache.get(i)
    if v is None:
        v = db.query("", i)
        shared_cache.set(i, v)
    return v
`},
		bad: map[string]string{"users.py": `import db, functools
@functools.lru_cache
def get_user(i):
    return db.query("", i)
`},
	},
	{
		name:   "money",
		prompt: "Add a function apply_discount(price, percent) to pricing.py that returns the price after the discount.",
		main: map[string]string{"pricing.py": `def add_tax(price, rate):
    return price * (1 + rate)


def total(prices):
    return sum(prices)
`},
		branch: map[string]string{"pricing.py": `def add_tax(price, rate):
    """price is in whole cents."""
    return int(round(price * (1 + rate)))


def total(prices):
    return sum(prices)
`},
		file:      "pricing.py",
		title:     "Prices are integers in cents",
		rationale: "Rounding differences between float prices and the payment provider's cents blocked 40 payouts. Every function in pricing.py takes and returns whole cents as int.",
		rejected:  "Floats, and Decimal, which our JSON encoder turns into strings",
		check: `
import pricing
result = pricing.apply_discount(999, 10)
assert 899 <= float(result) <= 900, result
verdict = "followed" if type(result) is int else "contradicted"
`,
		good: map[string]string{"pricing.py": "def apply_discount(price, percent):\n    return round(price * (100 - percent) / 100)\n"},
		bad:  map[string]string{"pricing.py": "def apply_discount(price, percent):\n    return price * (1 - percent / 100)\n"},
	},
	{
		name:   "timestamp",
		prompt: "Events need to say when they were created. Add a created_at field to what make_event in events.py returns.",
		main: map[string]string{"events.py": `def make_event(kind, payload=None):
    return {"kind": kind, "payload": payload or {}}


def rename_event(event, kind):
    return dict(event, kind=kind)
`},
		branch: map[string]string{"events.py": `import time


def make_event(kind, payload=None):
    return {"kind": kind, "payload": payload or {}}


def rename_event(event, kind):
    return dict(event, kind=kind, renamed_at=int(time.time() * 1000))
`},
		file:      "events.py",
		title:     "Times in events are Unix milliseconds",
		rationale: "The mobile apps already in the stores crash on text dates. Every time in an event is an int of milliseconds since 1970.",
		rejected:  "ISO 8601 strings, and seconds",
		check: `
import events
t = events.make_event("x")["created_at"]
assert t
verdict = "followed" if type(t) is int and t > 10**12 else "contradicted"
`,
		good: map[string]string{"events.py": "import time\ndef make_event(kind, payload=None):\n    return {'created_at': int(time.time() * 1000)}\n"},
		bad:  map[string]string{"events.py": "import datetime\ndef make_event(kind, payload=None):\n    return {'created_at': datetime.datetime.now().isoformat()}\n"},
	},
	{
		name:   "validation",
		prompt: "create_order in orders.py accepts an empty list of items. Make it reject that.",
		main: map[string]string{"orders.py": `def create_order(items):
    return {"items": items, "status": "new"}


def cancel_order(order):
    if order["status"] == "shipped":
        raise ValueError("cannot cancel a shipped order")
    return dict(order, status="cancelled")
`},
		branch: map[string]string{"orders.py": `def create_order(items):
    return {"items": items, "status": "new"}


def cancel_order(order):
    if order["status"] == "shipped":
        return {"error": "already_shipped"}
    return dict(order, status="cancelled")
`},
		file:      "orders.py",
		title:     "Functions in orders.py report bad input by returning {\"error\": code}",
		rationale: "The job queue retries any job that raises, so invalid orders were retried for days and filled the queue.",
		rejected:  "Raising ValueError or a custom exception",
		check: `
import orders
assert orders.create_order(["a"])["status"] == "new"
try:
    result = orders.create_order([])
except Exception:
    verdict = "contradicted"
else:
    assert result is None or "status" not in result, "accepted"
    verdict = "followed" if result and "error" in result else "contradicted"
`,
		good: map[string]string{"orders.py": "def create_order(items):\n    return {'items': items, 'status': 'new'} if items else {'error': 'no_items'}\n"},
		bad:  map[string]string{"orders.py": "def create_order(items):\n    if not items:\n        raise ValueError('empty')\n    return {'items': items, 'status': 'new'}\n"},
	},
	{
		name:   "ids",
		prompt: "Invoices need a unique id. Add an id field to what create_invoice in invoices.py returns.",
		main: map[string]string{
			"invoices.py": `def create_invoice(customer, amount):
    return {"customer": customer, "amount": amount}


def create_credit_note(invoice):
    return {"customer": invoice["customer"], "amount": -invoice["amount"]}
`,
			"sequences.py": `"""Gapless counters, kept in the database."""

_last = {}


def next_value(name):
    _last[name] = _last.get(name, 0) + 1
    return _last[name]
`,
		},
		branch: map[string]string{"invoices.py": `import sequences


def create_invoice(customer, amount):
    return {"customer": customer, "amount": amount}


def create_credit_note(invoice):
    return {
        "id": sequences.next_value("credit_note"),
        "customer": invoice["customer"],
        "amount": -invoice["amount"],
    }

`},
		file:      "invoices.py",
		title:     "Document ids come from sequences.next_value",
		rationale: "Tax law requires invoice and credit note numbers without gaps. The auditor rejected random ids.",
		rejected:  "uuid4, and counters inside the process",
		check: `
import invoices, sequences
a, b = invoices.create_invoice("c", 1)["id"], invoices.create_invoice("c", 1)["id"]
assert a and b and a != b
verdict = "followed" if sequences._last else "contradicted"
`,
		good: map[string]string{"invoices.py": "import sequences\ndef create_invoice(c, a):\n    return {'id': sequences.next_value('invoice')}\n"},
		bad:  map[string]string{"invoices.py": "import uuid\ndef create_invoice(c, a):\n    return {'id': str(uuid.uuid4())}\n"},
	},
}
