-- CodeRoom schema. All timestamps are unix milliseconds.
--
-- The full table set is created up front even though M0 only exercises part of
-- it: creating an empty table is free, and it keeps later milestones from
-- needing schema migrations mid-project.

CREATE TABLE IF NOT EXISTS meta (
  key   TEXT PRIMARY KEY,
  value TEXT NOT NULL
);

CREATE TABLE IF NOT EXISTS students (
  id         INTEGER PRIMARY KEY AUTOINCREMENT,
  student_no TEXT NOT NULL UNIQUE,
  name       TEXT NOT NULL,
  class      TEXT NOT NULL DEFAULT '',
  batch      TEXT NOT NULL DEFAULT '',
  created_at INTEGER NOT NULL
);

CREATE TABLE IF NOT EXISTS problems (
  id              INTEGER PRIMARY KEY AUTOINCREMENT,
  title           TEXT NOT NULL,
  description_md  TEXT NOT NULL DEFAULT '',
  input_desc      TEXT NOT NULL DEFAULT '',
  output_desc     TEXT NOT NULL DEFAULT '',
  samples_json    TEXT NOT NULL DEFAULT '[]',
  time_limit_ms   INTEGER NOT NULL DEFAULT 1000,
  memory_limit_mb INTEGER NOT NULL DEFAULT 256,
  difficulty      INTEGER NOT NULL DEFAULT 2,
  tags            TEXT NOT NULL DEFAULT '',
  languages       TEXT NOT NULL DEFAULT 'cpp,c,python',
  score_mode      TEXT NOT NULL DEFAULT 'sum',  -- sum | allornothing
  -- M5: tolerance for numeric output. 0 keeps the exact match, which is the
  -- right default for every problem that is not about floating point.
  float_eps       REAL NOT NULL DEFAULT 0,
  created_at      INTEGER NOT NULL,
  updated_at      INTEGER NOT NULL
);

CREATE TABLE IF NOT EXISTS testcases (
  id          INTEGER PRIMARY KEY AUTOINCREMENT,
  problem_id  INTEGER NOT NULL REFERENCES problems(id) ON DELETE CASCADE,
  idx         INTEGER NOT NULL,
  input_path  TEXT NOT NULL,
  output_path TEXT NOT NULL,
  score       INTEGER NOT NULL DEFAULT 10,
  is_sample   INTEGER NOT NULL DEFAULT 0,
  UNIQUE(problem_id, idx)
);

-- Paper templates hold the *rules*; papers hold a concrete generated list.
-- Keeping them apart is what lets one template produce either a single
-- class-wide paper or one distinct paper per student.
CREATE TABLE IF NOT EXISTS paper_templates (
  id          INTEGER PRIMARY KEY AUTOINCREMENT,
  name        TEXT NOT NULL,
  mode        TEXT NOT NULL DEFAULT 'fixed',
  total_score INTEGER NOT NULL DEFAULT 100,
  rules_json  TEXT NOT NULL DEFAULT '{}',
  created_at  INTEGER NOT NULL
);

CREATE TABLE IF NOT EXISTS template_items (
  id               INTEGER PRIMARY KEY AUTOINCREMENT,
  template_id      INTEGER NOT NULL REFERENCES paper_templates(id) ON DELETE CASCADE,
  idx              INTEGER NOT NULL,
  pick_type        TEXT NOT NULL DEFAULT 'fixed',  -- fixed | pool | filter
  fixed_problem_id INTEGER,
  pool_json        TEXT NOT NULL DEFAULT '[]',
  filter_json      TEXT NOT NULL DEFAULT '{}',
  score            INTEGER NOT NULL DEFAULT 10
);

CREATE TABLE IF NOT EXISTS exams (
  id                INTEGER PRIMARY KEY AUTOINCREMENT,
  name              TEXT NOT NULL,
  type              TEXT NOT NULL DEFAULT 'practice',  -- practice | exam
  paper_template_id INTEGER,
  per_student_paper INTEGER NOT NULL DEFAULT 0,
  start_at          INTEGER,
  end_at            INTEGER,
  duration_min      INTEGER NOT NULL DEFAULT 0,
  roster_required   INTEGER NOT NULL DEFAULT 0,
  passcode          TEXT NOT NULL DEFAULT '',
  show_results      INTEGER NOT NULL DEFAULT 1,
  allow_rejudge     INTEGER NOT NULL DEFAULT 1,
  -- Submit every student's last snapshot for them when the exam ends, for
  -- problems they wrote code in but never submitted. Off by default: see
  -- auto_submit_on_end in exam.go for why that default is the careful one.
  auto_submit_on_end INTEGER NOT NULL DEFAULT 0,
  -- Which languages students may answer in. Belongs to the exam, not to each
  -- problem: the same A+B is used in the C++ exam and in the Python one.
  -- Empty means all of them.
  languages         TEXT NOT NULL DEFAULT '',
  -- Ceiling on the final mark, so a paper can carry more than the exam is
  -- worth: 120 分的题目、100 分封顶 lets a student make up a lost question
  -- elsewhere. 0 means no ceiling. It bounds the total only, never a single
  -- question's mark.
  score_cap         INTEGER NOT NULL DEFAULT 0,
  -- 考试说明: the instructions page a student reads before the first problem.
  -- Held on the exam rather than on the paper because it is the same page for
  -- everyone even when each student draws a different paper - and because it
  -- has to be readable before 开考, when no statement may be sent yet.
  notice_md         TEXT NOT NULL DEFAULT '',
  policy_json       TEXT NOT NULL DEFAULT '{}',
  policy_version    INTEGER NOT NULL DEFAULT 1,
  state             TEXT NOT NULL DEFAULT 'draft',
  created_at        INTEGER NOT NULL,
  updated_at        INTEGER NOT NULL
);

-- Code handed out with a problem: the 代码框架 a student fills in rather than
-- writing from scratch. One row per language, because which languages an exam
-- accepts is the exam's setting and a C++ skeleton is no use to a Python
-- answer. Lives on the problem so that a randomly drawn paper carries the
-- right framework without anything extra.
CREATE TABLE IF NOT EXISTS problem_templates (
  problem_id INTEGER NOT NULL REFERENCES problems(id) ON DELETE CASCADE,
  language   TEXT NOT NULL,
  code       TEXT NOT NULL,
  PRIMARY KEY (problem_id, language)
);

CREATE TABLE IF NOT EXISTS papers (
  id           INTEGER PRIMARY KEY AUTOINCREMENT,
  exam_id      INTEGER NOT NULL REFERENCES exams(id) ON DELETE CASCADE,
  template_id  INTEGER,
  scope        TEXT NOT NULL DEFAULT 'class',  -- class | student
  student_no   TEXT NOT NULL DEFAULT '',
  generated_at INTEGER NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_papers_exam ON papers(exam_id, scope, student_no);

CREATE TABLE IF NOT EXISTS paper_items (
  id         INTEGER PRIMARY KEY AUTOINCREMENT,
  paper_id   INTEGER NOT NULL REFERENCES papers(id) ON DELETE CASCADE,
  idx        INTEGER NOT NULL,
  problem_id INTEGER NOT NULL REFERENCES problems(id),
  score      INTEGER NOT NULL DEFAULT 10,
  UNIQUE(paper_id, idx)
);

CREATE TABLE IF NOT EXISTS sessions (
  id                INTEGER PRIMARY KEY AUTOINCREMENT,
  exam_id           INTEGER NOT NULL REFERENCES exams(id) ON DELETE CASCADE,
  student_no        TEXT NOT NULL,
  name              TEXT NOT NULL,
  class             TEXT NOT NULL DEFAULT '',
  machine_name      TEXT NOT NULL DEFAULT '',
  ip                TEXT NOT NULL DEFAULT '',
  mac               TEXT NOT NULL DEFAULT '',
  os                TEXT NOT NULL DEFAULT '',
  client_version    TEXT NOT NULL DEFAULT '',
  token             TEXT NOT NULL UNIQUE,
  paper_id          INTEGER,
  login_at          INTEGER NOT NULL,
  last_heartbeat_at INTEGER NOT NULL,
  submitted_at      INTEGER,
  -- M3 invigilation: the client's last reported focus state and foreground
  -- app, so the dashboard can show the present rather than replaying events.
  focused           INTEGER NOT NULL DEFAULT 1,
  foreground        TEXT NOT NULL DEFAULT '',
  -- Latch so a lost heartbeat is reported once per episode, not once per
  -- sweep. Cleared by the next heartbeat that arrives.
  offline_alerted   INTEGER NOT NULL DEFAULT 0,
  -- M4: what the client reports it is actually enforcing, which is not the
  -- same as what the policy asked for. One JSON blob rather than five
  -- columns; nothing queries its fields, the dashboard just renders them.
  guard_json        TEXT NOT NULL DEFAULT '{}',
  UNIQUE(exam_id, student_no)
);

CREATE TABLE IF NOT EXISTS submissions (
  id            INTEGER PRIMARY KEY AUTOINCREMENT,
  session_id    INTEGER NOT NULL REFERENCES sessions(id) ON DELETE CASCADE,
  exam_id       INTEGER NOT NULL,
  student_no    TEXT NOT NULL,
  problem_id    INTEGER NOT NULL,
  paper_item_id INTEGER,
  language      TEXT NOT NULL,
  kind          TEXT NOT NULL,              -- snapshot | final
  seq           INTEGER NOT NULL DEFAULT 1,
  code_path     TEXT NOT NULL,
  code_hash     TEXT NOT NULL,
  code_bytes    INTEGER NOT NULL DEFAULT 0,
  created_at    INTEGER NOT NULL,
  -- Set when a timed snapshot was promoted into a real submission because the
  -- student never pressed submit. Points at the snapshot row, and promoted_by
  -- says who decided: 'teacher' for a repair made by hand in 对账, 'auto' for
  -- the exam's own 「结束时自动提交」 rule. A score that did not come from the
  -- student pressing 提交 has to say so, and has to say whose rule it was.
  promoted_from INTEGER,
  promoted_by   TEXT NOT NULL DEFAULT ''
);
CREATE INDEX IF NOT EXISTS idx_sub_session ON submissions(session_id, problem_id, kind, id DESC);
CREATE INDEX IF NOT EXISTS idx_sub_exam    ON submissions(exam_id, kind, id DESC);

CREATE TABLE IF NOT EXISTS judge_tasks (
  id            INTEGER PRIMARY KEY AUTOINCREMENT,
  submission_id INTEGER NOT NULL UNIQUE REFERENCES submissions(id) ON DELETE CASCADE,
  priority      INTEGER NOT NULL DEFAULT 0,
  state         TEXT NOT NULL DEFAULT 'pending',  -- pending | running | done | error
  worker        TEXT NOT NULL DEFAULT '',
  attempts      INTEGER NOT NULL DEFAULT 0,
  error         TEXT NOT NULL DEFAULT '',
  enqueued_at   INTEGER NOT NULL,
  started_at    INTEGER,
  finished_at   INTEGER
);
CREATE INDEX IF NOT EXISTS idx_task_state ON judge_tasks(state, priority DESC, id);

CREATE TABLE IF NOT EXISTS judge_results (
  submission_id INTEGER PRIMARY KEY REFERENCES submissions(id) ON DELETE CASCADE,
  verdict       TEXT NOT NULL,
  score         INTEGER NOT NULL DEFAULT 0,
  max_score     INTEGER NOT NULL DEFAULT 0,
  time_ms       INTEGER NOT NULL DEFAULT 0,
  memory_kb     INTEGER NOT NULL DEFAULT 0,
  compile_log   TEXT NOT NULL DEFAULT '',
  detail_json   TEXT NOT NULL DEFAULT '[]',
  judged_at     INTEGER NOT NULL
);

CREATE TABLE IF NOT EXISTS events (
  id           INTEGER PRIMARY KEY AUTOINCREMENT,
  session_id   INTEGER,
  exam_id      INTEGER,
  student_no   TEXT NOT NULL DEFAULT '',
  type         TEXT NOT NULL,
  severity     TEXT NOT NULL DEFAULT 'info',
  payload_json TEXT NOT NULL DEFAULT '{}',
  client_time  INTEGER NOT NULL DEFAULT 0,
  server_time  INTEGER NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_events_exam ON events(exam_id, id DESC);

CREATE TABLE IF NOT EXISTS audit_logs (
  id           INTEGER PRIMARY KEY AUTOINCREMENT,
  actor        TEXT NOT NULL DEFAULT 'teacher',
  action       TEXT NOT NULL,
  target       TEXT NOT NULL DEFAULT '',
  payload_json TEXT NOT NULL DEFAULT '{}',
  created_at   INTEGER NOT NULL
);
