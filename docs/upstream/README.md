<h1 align="center">
  <img src="atel.svg" alt="atel" width="480">
</h1>

<p align="center"><strong>Project-local agent telemetry, stored in SQLite.</strong></p>

I've been building `atel` into my harness because I wanted to be able to go back and see everything that an agent did. There are two reasons for this:

1. I use agents for security work. I don't want my agents to hack Hugging Face. If they do, I would like to have some level of telemetry on the attack so I can be invited to Black Hat to give a talk on it. 
2. I often find myself realizing that I should probably just turn whatever action the model took into a deterministic tool. If I closed out the session, all the context was gone and I had no way of telling the model to take the exact same steps and turn the process into a tool.

`atel` records the events `Pi`, `omp`, and `Codex` report and stores them locally in `.atel/events.sqlite` for each project. You can sort of think of this as a project file for telemetry, much like `AGENTS.md` is a project file for instructions.

## Install

On macOS or Linux, install Go 1.25.8 or newer. From the root of this repository, run:

```sh
go install ./cmd/atel
atel version
```

If your shell cannot find `atel`, add `go env GOBIN`’s output to your `PATH` (if empty, use `$(go env GOPATH)/bin`).

## Record a session

From the project directory, run:

```sh
atel init
```

Then start `Pi`, `omp`, or `Codex` from that project. `Pi` must trust the project extension. In `Codex`, trust the project and use `/hooks` to review and trust the hooks. Run `atel sessions` to confirm that recording started, then inspect the output of `atel timeline --session SESSION_ID` for a native event. A configured adapter alone does not prove that it ran.

`atel init` adds `.atel/` to `.gitignore`, installs a project skill that reads `atel skill`, and configures recording for supported agents on `PATH`. Re-run it after installing another agent. Use `atel init --storage-only` to create just the database.

**Recordings stay local but can contain prompts, source code, and credentials.** `atel` does not redact secrets or delete old recordings. Review generated extensions and hooks before committing them: they contain machine-specific paths.

## Where atel fits into a harness

Normally I use `AGENTS.md` to tell the agent how I want it to work, and I build deterministic tools for the things I want it to do. I use `atel` to see how it actually uses those tools.

`Pi` and `omp` use extensions. `Codex` uses hooks or the JSONL stream from `atel run -- codex exec --json`. Either way, I can go back and see what arguments the agent passed to a tool and what it got back, without asking the model to keep a log.

![Local atel architecture: Pi, omp, Codex and custom harnesses supply events to the CLI. Review commands read the project's SQLite database and, for scoped reports, a separate scope manifest.](atel-flow.svg)

Here's how those events are organized in a project:

```text
Project
├── Session A
│   ├── Event 1   Session started
│   ├── Event 2   User prompt
│   ├── Event 3   Model usage
│   ├── Event 4   Tool started  ──┐
│   ├── Event 5   Tool finished ──┴── Action A
│   ├── Event 6   Model usage
│   ├── Event 7   Tool started  ──┐
│   └── Event 8   Tool finished ──┴── Action B
├── Session B
├── Session C
└── .atel/
    ├── events.sqlite
    └── scopes/
        └── assessment-1.json
```

`atel actions` pairs events 4 and 5 in this example so I can look at the arguments and the result together. If the agent got it wrong the first time and figured it out the second time, I can compare Action A to Action B. If I see it make the same mistake across sessions, I probably need to change how the tool works or how I've documented it in `AGENTS.md`.

Before I have another agent review the work, I run `atel scope create assessment-1`. That scope gives the agent a fixed set of sessions and a cutoff so its own review doesn't get included in the analysis.

## Review a session

Run `atel sessions` to list recent sessions. Replace `SESSION_ID` with an ID from the list.

```sh
atel summary SESSION_ID
atel timeline --session SESSION_ID
```

## Improve your harness

Here’s an example of something I’d ask an agent to do:

> Run `atel skill` to see how to use atel. Go through the last five sessions and find tools you had trouble using. Where did you get stuck? What finally worked? What should I change in my harness so you get it right the first time?

I can also ask which repeated steps are worth turning into a tool. The agent uses recorded calls to support its proposal; `atel` doesn't build or run the tool.

![A Pi agent lists sessions with `atel sessions`, inspects tool arguments and results with `atel actions` and `atel action`, and cites repeated calls in a deterministic tool proposal.](atel-deterministic-tools.svg)

### Example: Prepping atel for release and debuggin with atel

I've been using a new system I built called `Slingshot` to manage the release of software. I built it yesterday. It's not very good yet. I asked an agent to check whether atel was ready to open source. Ten minutes later, the agent was done making changes. It took another ten minutes to get those changes onto `main`.

I had an agent go back through the telemetry and the corresponding `Pi` session. Here's what it found using `atel`:

![An agent's review of the Pi session, from the release readiness request at 23:30 to confirmation that the changes were published at 23:50.](atel-slingshot-review.png)

Turns out I spent half the session troubleshooting the tool I built to save me time.

If I'd just looked at the diff, I'd have seen what the agent changed in `atel`. I'd have missed the part where I needed to fix `Slingshot`.

## Sick stuff you can do

### Project Local:

Most agent harnesses store session logs (`~/.pi`, `~/.codex`, `~/.claude`, etc) but I think agent telemetry should live alongside the code, much like `AGENTS.md.`

I want each project to accumulate its own history of how agents interact with it as it evolves.

<img width="1089" height="201" alt="image" src="https://github.com/user-attachments/assets/1f3dd51c-969b-42f2-86ce-8a9d66ec0a79" />

### Discoverable:
When I start a new session, my agent already knows how to find the project's instructions by looking for AGENTS.md.

Atel makes it just as easy for an agent to discover and query the project's history without me having to explain where to find it.

<img width="1032" height="343" alt="image" src="https://github.com/user-attachments/assets/4d3201b1-fea6-4726-9a3a-e4908d1fb070" />

### Query-able: 
You could absolutely probably do this with existing JSONL session logs, but it gets messy and isn't token efficient. 

I'd much rather hand my agent a deterministic tool for querying telemetry than have it write a new Python script every time I have a question about something it did three weeks ago.

In this case (forgive the cursed screenshot) atel actions --search "python3 -c"  lets me find all the times my agent wrote disposable Python scripts without having to write another one off Python script.

<img width="2273" height="311" alt="image" src="https://github.com/user-attachments/assets/0783ac2d-39c3-4db2-9242-b1d2d72ed78b" />

###  Harness Agnostic
I use Pi almost exclusively, but I don't think my project's telemetry should be coupled to my choice of agent harness.

Atel currently supports Pi, omp, and Codex, all through the same query interface.


<img width="1435" height="115" alt="image" src="https://github.com/user-attachments/assets/d1c93a64-3c1a-4fdd-8768-96f2ff4b0ddc" />


### Portable: 

If I move a project to another machine, which I often do nowadays with remote environments, I can take its entire agent history with it.

There's no external service or dependency on the original machine's agent configuration. It's just a SQLite database in .atel/

I also don't have to worry about Project1 telemetry getting intermingled with Project2 telemetry

<img width="940" height="285" alt="image" src="https://github.com/user-attachments/assets/e45524bb-ab36-40c3-ac11-690a47856ca5" />


### Composable:

Because the underlying storage is SQLite, I can also just build whatever I want on top of it. A dashboard, a cost calculator, a tool that identifies when agents do something stupid a bunch of times in a row, etc

Here's a breakdown of my agent's tool usage in seven lines of SQL.

<img width="1137" height="479" alt="image" src="https://github.com/user-attachments/assets/84f4509b-b8fd-43ec-a8ee-57b4685446d7" />


### Self Improvement:

Sometimes I'll spend 30 minutes walking an agent through how to do something, only to realize three weeks later that I should've turned that process into a skill.

Now I can have a completely fresh agent reconstruct that session, including my corrections along the way, and turn it into a reusable skill. Prompt -> Output

<img width="1045" height="782" alt="image" src="https://github.com/user-attachments/assets/56ee82cc-78ce-450f-8060-21718783ee59" />

<img width="1029" height="493" alt="image" src="https://github.com/user-attachments/assets/608305e5-9637-4aad-a708-582c7b5daaa9" />


## Warnings

This will log sensitive information. That is quite literally its job. `Pi` will record your prompts, tool arguments, final results, and model usage by default.

Run `ATEL_PI_PROMPTS=0 pi` to omit user messages, `ATEL_PI_USAGE=0 pi` to omit model usage, or `ATEL_PI_TOOLS=0 pi` for metadata only.

In `Pi`, use `/atel off` to stop recording in the current session. This command and the `ATEL_PI_*` settings do not control `omp` or `Codex`. `omp` records native event bodies, including finalized messages and provider request/response events. `Codex` records the payloads exposed by the selected hooks or JSONL stream.

Don't commit your telemetry to git repos or I will find you and give you a firm talking to.

atel records activity through the agent's extension and hook APIs. For example, if an agent runs a Python script, atel can record the command and its output, but it won't see every file the script reads or every network request it makes.

