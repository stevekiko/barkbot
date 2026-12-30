package main

import (
	"database/sql"
	"errors"
	"fmt"
	"log"
	"net/url"
	"strings"
	"time"

	_ "modernc.org/sqlite"
)

const (
	defaultBarkServer = "https://api.day.app"
	unknownGroup      = "未知群组"
)

// Member 成员信息
type Member struct {
	ID          int64
	Username    string // Telegram 用户名（小写，不含 @）
	DisplayName string
	BarkKey     string
	BarkServer  string
}

// Push 一次群内推送及其确认状态
type Push struct {
	ID         int64
	MemberID   int64
	ChatID     int64
	MessageID  int
	SenderID   int64
	SenderName string
	Level      int       // 当前级别
	History    string    // 发送时间和历次升级记录（用于展示）
	Note       string    // 最近一次异常或停止说明（用于展示）
	Acked      bool      // 对方已确认
	NextAt     time.Time // 下一次自动升级的时间，零值表示不再升级
	CreatedAt  time.Time
}

// Group Bot 所在的群组
type Group struct {
	ChatID    int64
	Title     string
	Activated bool
}

// Store SQLite 存储。
// 出错时记录日志并返回零值，由界面层给出提示。
type Store struct {
	db *sql.DB
}

const schema = `
CREATE TABLE IF NOT EXISTS members (
    id INTEGER PRIMARY KEY AUTOINCREMENT,
    telegram_username TEXT UNIQUE NOT NULL,  -- Telegram 用户名（小写）
    display_name TEXT NOT NULL,              -- 显示名称
    bark_key TEXT NOT NULL,                  -- Bark 推送 Key
    bark_server TEXT DEFAULT 'https://api.day.app',
    created_at TIMESTAMP DEFAULT CURRENT_TIMESTAMP
);
CREATE TABLE IF NOT EXISTS push_log (
    id INTEGER PRIMARY KEY AUTOINCREMENT,
    target_username TEXT NOT NULL,   -- 推送目标用户名
    level INTEGER NOT NULL,          -- 通知级别（1/2/3）
    sender_id INTEGER,               -- 发送人 Telegram ID
    created_at TIMESTAMP DEFAULT CURRENT_TIMESTAMP
);
CREATE TABLE IF NOT EXISTS activated_groups (
    chat_id INTEGER PRIMARY KEY,
    title TEXT,
    created_at TIMESTAMP DEFAULT CURRENT_TIMESTAMP
);
CREATE TABLE IF NOT EXISTS known_groups (
    chat_id INTEGER PRIMARY KEY,
    title TEXT,
    updated_at TIMESTAMP DEFAULT CURRENT_TIMESTAMP
);
CREATE TABLE IF NOT EXISTS pushes (
    id INTEGER PRIMARY KEY AUTOINCREMENT,
    member_id INTEGER NOT NULL,
    chat_id INTEGER NOT NULL,
    message_id INTEGER NOT NULL,
    sender_id INTEGER NOT NULL,
    sender_name TEXT NOT NULL,
    level INTEGER NOT NULL,
    history TEXT NOT NULL,
    note TEXT NOT NULL,
    acked INTEGER NOT NULL,
    next_at INTEGER NOT NULL,        -- 下一次自动升级的时间（Unix 秒），0 表示不再升级
    created_at INTEGER NOT NULL      -- Unix 秒
);`

func openStore(path string) (*Store, error) {
	dsn := "file:" + (&url.URL{Path: path}).EscapedPath() + "?_pragma=busy_timeout(5000)&_pragma=journal_mode(WAL)"
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1) // SQLite 单写者，串行访问避免锁冲突
	if _, err := db.Exec(schema); err != nil {
		db.Close()
		return nil, fmt.Errorf("初始化数据库 %s 失败: %w", path, err)
	}
	return &Store{db: db}, nil
}

func (s *Store) Close() error { return s.db.Close() }

// exec 执行写操作，返回受影响的行数
func (s *Store) exec(op, query string, args ...any) (int64, bool) {
	res, err := s.db.Exec(query, args...)
	if err != nil {
		log.Printf("ERROR %s 异常: %v", op, err)
		return 0, false
	}
	n, _ := res.RowsAffected()
	return n, true
}

// inTx 在一个事务里依次执行多条写操作
func (s *Store) inTx(op string, fn func(tx *sql.Tx) error) bool {
	tx, err := s.db.Begin()
	if err == nil {
		if err = fn(tx); err == nil {
			err = tx.Commit()
		} else {
			_ = tx.Rollback()
		}
	}
	if err != nil {
		log.Printf("ERROR %s 异常: %v", op, err)
	}
	return err == nil
}

// ──────────────── 成员 ────────────────

const memberColumns = `id, telegram_username, display_name, bark_key, COALESCE(NULLIF(bark_server, ''), '` + defaultBarkServer + `')`

func scanMember(row interface{ Scan(...any) error }) (m Member, err error) {
	err = row.Scan(&m.ID, &m.Username, &m.DisplayName, &m.BarkKey, &m.BarkServer)
	return m, err
}

// AddMember 添加成员，用户名已存在时返回 false
func (s *Store) AddMember(username, displayName, barkKey string) bool {
	n, ok := s.exec("AddMember",
		`INSERT INTO members (telegram_username, display_name, bark_key, bark_server)
		 VALUES (?, ?, ?, ?) ON CONFLICT(telegram_username) DO NOTHING`,
		strings.ToLower(username), displayName, barkKey, defaultBarkServer)
	return ok && n > 0
}

func (s *Store) RemoveMember(username string) bool {
	n, ok := s.exec("RemoveMember", `DELETE FROM members WHERE telegram_username = ?`, strings.ToLower(username))
	return ok && n > 0
}

// Member 按用户名查询成员，不存在返回 false
func (s *Store) Member(username string) (Member, bool) {
	return s.memberWhere("telegram_username = ?", strings.ToLower(username))
}

// MemberByID 按 ID 查询成员，改用户名后仍能找到
func (s *Store) MemberByID(id int64) (Member, bool) {
	return s.memberWhere("id = ?", id)
}

func (s *Store) memberWhere(cond string, arg any) (Member, bool) {
	m, err := scanMember(s.db.QueryRow(`SELECT `+memberColumns+` FROM members WHERE `+cond, arg))
	if err != nil {
		if !errors.Is(err, sql.ErrNoRows) {
			log.Printf("ERROR Member 异常: %v", err)
		}
		return Member{}, false
	}
	return m, true
}

// Members 全部成员，按添加时间排序
func (s *Store) Members() []Member {
	rows, err := s.db.Query(`SELECT ` + memberColumns + ` FROM members ORDER BY created_at, id`)
	if err != nil {
		log.Printf("ERROR Members 异常: %v", err)
		return nil
	}
	defer rows.Close()
	var members []Member
	for rows.Next() {
		m, err := scanMember(rows)
		if err != nil {
			log.Printf("ERROR Members 异常: %v", err)
			return nil
		}
		members = append(members, m)
	}
	if err := rows.Err(); err != nil {
		log.Printf("ERROR Members 异常: %v", err)
		return nil
	}
	return members
}

// 可修改的成员字段（同时是列名白名单，防止 SQL 注入）
const (
	fieldDisplayName = "display_name"
	fieldUsername    = "telegram_username"
	fieldBarkKey     = "bark_key"
)

// UpdateMember 更新成员的单个字段
func (s *Store) UpdateMember(username, field, value string) bool {
	switch field {
	case fieldDisplayName, fieldBarkKey:
	case fieldUsername:
		value = strings.ToLower(value) // 用户名统一小写存储，与查询保持一致
	default:
		return false
	}
	n, ok := s.exec("UpdateMember",
		`UPDATE members SET `+field+` = ? WHERE telegram_username = ?`, value, strings.ToLower(username))
	return ok && n > 0
}

// LogPush 记录一次成功的推送
func (s *Store) LogPush(target string, level int, senderID int64) {
	s.exec("LogPush", `INSERT INTO push_log (target_username, level, sender_id) VALUES (?, ?, ?)`, target, level, senderID)
}

// ──────────────── 推送确认 ────────────────

const pushColumns = `id, member_id, chat_id, message_id, sender_id, sender_name, level, history, note, acked, next_at, created_at`

func scanPush(row interface{ Scan(...any) error }) (p Push, err error) {
	var nextAt, createdAt int64
	err = row.Scan(&p.ID, &p.MemberID, &p.ChatID, &p.MessageID, &p.SenderID, &p.SenderName,
		&p.Level, &p.History, &p.Note, &p.Acked, &nextAt, &createdAt)
	if nextAt != 0 {
		p.NextAt = time.Unix(nextAt, 0)
	}
	p.CreatedAt = time.Unix(createdAt, 0)
	return p, err
}

func unixOrZero(t time.Time) int64 {
	if t.IsZero() {
		return 0
	}
	return t.Unix()
}

// AddPush 登记一次推送，成功后写入 p.ID
func (s *Store) AddPush(p *Push) bool {
	res, err := s.db.Exec(`INSERT INTO pushes
		(member_id, chat_id, message_id, sender_id, sender_name, level, history, note, acked, next_at, created_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		p.MemberID, p.ChatID, p.MessageID, p.SenderID, p.SenderName, p.Level, p.History, p.Note, p.Acked,
		unixOrZero(p.NextAt), p.CreatedAt.Unix())
	if err == nil {
		p.ID, err = res.LastInsertId()
	}
	if err != nil {
		log.Printf("ERROR AddPush 异常: %v", err)
	}
	return err == nil
}

// SavePush 保存推送的级别、记录和确认状态
func (s *Store) SavePush(p Push) bool {
	n, ok := s.exec("SavePush", `UPDATE pushes SET level = ?, history = ?, note = ?, acked = ?, next_at = ? WHERE id = ?`,
		p.Level, p.History, p.Note, p.Acked, unixOrZero(p.NextAt), p.ID)
	return ok && n > 0
}

func (s *Store) Push(id int64) (Push, bool) {
	p, err := scanPush(s.db.QueryRow(`SELECT `+pushColumns+` FROM pushes WHERE id = ?`, id))
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		log.Printf("ERROR Push 异常: %v", err)
	}
	return p, err == nil
}

// HasPush 该消息上是否已经发出过推送
func (s *Store) HasPush(chatID int64, messageID int) bool {
	var exists bool
	if err := s.db.QueryRow(`SELECT EXISTS(SELECT 1 FROM pushes WHERE chat_id = ? AND message_id = ?)`, chatID, messageID).Scan(&exists); err != nil {
		log.Printf("ERROR HasPush 异常: %v", err)
	}
	return exists
}

// DuePushes 到期需要升级的推送
func (s *Store) DuePushes(now time.Time) []Push {
	rows, err := s.db.Query(`SELECT `+pushColumns+` FROM pushes WHERE next_at > 0 AND next_at <= ? ORDER BY next_at`, now.Unix())
	if err != nil {
		log.Printf("ERROR DuePushes 异常: %v", err)
		return nil
	}
	defer rows.Close()
	var due []Push
	for rows.Next() {
		p, err := scanPush(rows)
		if err != nil {
			log.Printf("ERROR DuePushes 异常: %v", err)
			return nil
		}
		due = append(due, p)
	}
	if err := rows.Err(); err != nil {
		log.Printf("ERROR DuePushes 异常: %v", err)
		return nil
	}
	return due
}

// PostponePushes 把早于 t 的升级时间推迟到 t
func (s *Store) PostponePushes(t time.Time) {
	s.exec("PostponePushes", `UPDATE pushes SET next_at = ? WHERE next_at > 0 AND next_at < ?`, t.Unix(), t.Unix())
}

// PrunePushes 清理早于 t 的推送确认记录（不影响 push_log）
func (s *Store) PrunePushes(t time.Time) {
	s.exec("PrunePushes", `DELETE FROM pushes WHERE created_at < ?`, t.Unix())
}

// ──────────────── 群组 ────────────────

func (s *Store) ActivateGroup(chatID int64, title string) bool {
	_, ok := s.exec("ActivateGroup", `INSERT OR REPLACE INTO activated_groups (chat_id, title) VALUES (?, ?)`, chatID, title)
	return ok
}

func (s *Store) DeactivateGroup(chatID int64) bool {
	n, ok := s.exec("DeactivateGroup", `DELETE FROM activated_groups WHERE chat_id = ?`, chatID)
	return ok && n > 0
}

func (s *Store) IsGroupActivated(chatID int64) bool {
	var on bool
	if err := s.db.QueryRow(`SELECT EXISTS(SELECT 1 FROM activated_groups WHERE chat_id = ?)`, chatID).Scan(&on); err != nil {
		log.Printf("ERROR IsGroupActivated 异常: %v", err)
	}
	return on
}

// UpsertKnownGroup 登记 Bot 所在的群组，已存在则更新群名
func (s *Store) UpsertKnownGroup(chatID int64, title string) bool {
	return s.inTx("UpsertKnownGroup", func(tx *sql.Tx) error {
		if _, err := tx.Exec(`INSERT INTO known_groups (chat_id, title) VALUES (?, ?)
			ON CONFLICT(chat_id) DO UPDATE SET title = excluded.title, updated_at = CURRENT_TIMESTAMP`, chatID, title); err != nil {
			return err
		}
		// 同步更新已激活群组里保存的群名
		_, err := tx.Exec(`UPDATE activated_groups SET title = ? WHERE chat_id = ?`, title, chatID)
		return err
	})
}

// ForgetGroup 移除群组记录并取消激活
func (s *Store) ForgetGroup(chatID int64) bool {
	return s.inTx("ForgetGroup", func(tx *sql.Tx) error {
		if _, err := tx.Exec(`DELETE FROM known_groups WHERE chat_id = ?`, chatID); err != nil {
			return err
		}
		_, err := tx.Exec(`DELETE FROM activated_groups WHERE chat_id = ?`, chatID)
		return err
	})
}

// Groups Bot 所在的全部群组。
// 合并 known_groups 与 activated_groups，很早以前激活、未登记过的群组也会列出。
func (s *Store) Groups() []Group {
	rows, err := s.db.Query(`
		SELECT k.chat_id AS chat_id, COALESCE(NULLIF(k.title, ''), '` + unknownGroup + `') AS title,
		       EXISTS(SELECT 1 FROM activated_groups a WHERE a.chat_id = k.chat_id) AS activated
		FROM known_groups k
		UNION
		SELECT a.chat_id, COALESCE(NULLIF(a.title, ''), '` + unknownGroup + `'), 1
		FROM activated_groups a
		WHERE a.chat_id NOT IN (SELECT chat_id FROM known_groups)
		ORDER BY activated DESC, title`)
	if err != nil {
		log.Printf("ERROR Groups 异常: %v", err)
		return nil
	}
	defer rows.Close()
	var groups []Group
	for rows.Next() {
		var g Group
		if err := rows.Scan(&g.ChatID, &g.Title, &g.Activated); err != nil {
			log.Printf("ERROR Groups 异常: %v", err)
			return nil
		}
		groups = append(groups, g)
	}
	if err := rows.Err(); err != nil {
		log.Printf("ERROR Groups 异常: %v", err)
		return nil
	}
	return groups
}

// GroupTitle 已登记的群名，没有记录时返回 false
func (s *Store) GroupTitle(chatID int64) (string, bool) {
	for _, g := range s.Groups() {
		if g.ChatID == chatID {
			return g.Title, true
		}
	}
	return "", false
}
