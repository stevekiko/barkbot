"""
数据库模块 — SQLite 存储成员信息和推送日志

表结构：
  - members:  成员信息（用户名、显示名、Bark Key 等）
  - push_log: 推送记录（目标、级别、发送人、时间）
  - activated_groups: 已激活（启用推送）的群组
  - known_groups: Bot 当前所在的全部群组（用于群组管理面板）
"""

from __future__ import annotations

import logging
import sqlite3
from config import DB_PATH

logger = logging.getLogger(__name__)


def get_conn() -> sqlite3.Connection:
    """获取数据库连接，使用 WAL 模式提升并发性能"""
    conn = sqlite3.connect(DB_PATH)
    conn.row_factory = sqlite3.Row   # 查询结果可通过列名访问
    conn.execute("PRAGMA journal_mode=WAL")
    return conn


def init_db():
    """初始化数据库，创建必要的表（如果不存在）"""
    conn = get_conn()
    conn.executescript("""
        CREATE TABLE IF NOT EXISTS members (
            id INTEGER PRIMARY KEY AUTOINCREMENT,
            telegram_username TEXT UNIQUE NOT NULL,  -- Telegram 用户名（小写）
            display_name TEXT NOT NULL,              -- 显示名称
            bark_key TEXT NOT NULL,                  -- Bark 推送 Key
            bark_server TEXT DEFAULT 'https://api.day.app',  -- Bark 服务器地址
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
    """)
    conn.commit()
    conn.close()


def add_member(username: str, display_name: str, bark_key: str, bark_server: str = "https://api.day.app") -> bool:
    """
    添加成员

    返回: True 添加成功，False 用户名已存在或其他异常
    """
    try:
        conn = get_conn()
        try:
            conn.execute(
                "INSERT INTO members (telegram_username, display_name, bark_key, bark_server) VALUES (?, ?, ?, ?)",
                (username.lower(), display_name, bark_key, bark_server),
            )
            conn.commit()
            return True
        except sqlite3.IntegrityError:
            # 用户名已存在（UNIQUE 约束冲突）
            return False
        finally:
            conn.close()
    except Exception as e:
        logger.error(f"add_member 异常: {e}")
        return False


def remove_member(username: str) -> bool:
    """删除成员，返回是否成功删除"""
    try:
        conn = get_conn()
        cursor = conn.execute("DELETE FROM members WHERE telegram_username = ?", (username.lower(),))
        conn.commit()
        deleted = cursor.rowcount > 0
        conn.close()
        return deleted
    except Exception as e:
        logger.error(f"remove_member 异常: {e}")
        return False


def get_member(username: str) -> dict | None:
    """根据用户名查询成员信息，不存在返回 None"""
    try:
        conn = get_conn()
        row = conn.execute("SELECT * FROM members WHERE telegram_username = ?", (username.lower(),)).fetchone()
        conn.close()
        return dict(row) if row else None
    except Exception as e:
        logger.error(f"get_member 异常: {e}")
        return None


def get_all_members() -> list[dict]:
    """获取全部成员列表，按创建时间排序"""
    try:
        conn = get_conn()
        rows = conn.execute("SELECT * FROM members ORDER BY created_at").fetchall()
        conn.close()
        return [dict(r) for r in rows]
    except Exception as e:
        logger.error(f"get_all_members 异常: {e}")
        return []


def update_member(username: str, field: str, value: str) -> bool:
    """
    更新成员信息

    参数:
        field: 允许修改的字段（display_name、telegram_username 或 bark_key）
        value: 新值

    返回: True 更新成功，False 失败
    """
    # 白名单校验，防止 SQL 注入
    if field not in ("display_name", "telegram_username", "bark_key"):
        return False
    if field == "telegram_username":
        value = value.lower()  # 用户名统一小写存储，与查询保持一致
    try:
        conn = get_conn()
        cursor = conn.execute(
            f"UPDATE members SET {field} = ? WHERE telegram_username = ?",
            (value, username.lower()),
        )
        conn.commit()
        updated = cursor.rowcount > 0
        conn.close()
        return updated
    except Exception as e:
        logger.error(f"update_member 异常: {e}")
        return False


def log_push(target_username: str, level: int, sender_id: int):
    """记录一次推送操作到日志表"""
    try:
        conn = get_conn()
        conn.execute(
            "INSERT INTO push_log (target_username, level, sender_id) VALUES (?, ?, ?)",
            (target_username, level, sender_id),
        )
        conn.commit()
        conn.close()
    except Exception as e:
        logger.error(f"log_push 异常: {e}")


def activate_group(chat_id: int, title: str) -> bool:
    """激活群组"""
    try:
        conn = get_conn()
        conn.execute(
            "INSERT OR REPLACE INTO activated_groups (chat_id, title) VALUES (?, ?)",
            (chat_id, title),
        )
        conn.commit()
        conn.close()
        return True
    except Exception as e:
        logger.error(f"activate_group 异常: {e}")
        return False


def deactivate_group(chat_id: int) -> bool:
    """取消激活群组"""
    try:
        conn = get_conn()
        cursor = conn.execute("DELETE FROM activated_groups WHERE chat_id = ?", (chat_id,))
        conn.commit()
        deleted = cursor.rowcount > 0
        conn.close()
        return deleted
    except Exception as e:
        logger.error(f"deactivate_group 异常: {e}")
        return False


def is_group_activated(chat_id: int) -> bool:
    """检查群组是否已经被激活"""
    try:
        conn = get_conn()
        row = conn.execute("SELECT 1 FROM activated_groups WHERE chat_id = ?", (chat_id,)).fetchone()
        conn.close()
        return bool(row)
    except Exception as e:
        logger.error(f"is_group_activated 异常: {e}")
        return False


def upsert_known_group(chat_id: int, title: str) -> bool:
    """记录 Bot 所在的群组（已存在则更新群名）"""
    try:
        conn = get_conn()
        conn.execute(
            "INSERT INTO known_groups (chat_id, title) VALUES (?, ?) "
            "ON CONFLICT(chat_id) DO UPDATE SET title = excluded.title, updated_at = CURRENT_TIMESTAMP",
            (chat_id, title),
        )
        # 同步更新已激活群组里保存的群名
        conn.execute("UPDATE activated_groups SET title = ? WHERE chat_id = ?", (title, chat_id))
        conn.commit()
        conn.close()
        return True
    except Exception as e:
        logger.error(f"upsert_known_group 异常: {e}")
        return False


def forget_group(chat_id: int) -> bool:
    """Bot 离开群组后清理：移除群组记录并取消激活"""
    try:
        conn = get_conn()
        conn.execute("DELETE FROM known_groups WHERE chat_id = ?", (chat_id,))
        conn.execute("DELETE FROM activated_groups WHERE chat_id = ?", (chat_id,))
        conn.commit()
        conn.close()
        return True
    except Exception as e:
        logger.error(f"forget_group 异常: {e}")
        return False


def get_all_groups() -> list[dict]:
    """
    获取 Bot 所在的全部群组（含激活状态）

    合并 known_groups 与 activated_groups，
    这样升级前就已激活的群组也会出现在列表里。
    返回: [{"chat_id": int, "title": str, "activated": bool}, ...]
    """
    try:
        conn = get_conn()
        rows = conn.execute("""
            SELECT k.chat_id AS chat_id, k.title AS title,
                   EXISTS(SELECT 1 FROM activated_groups a WHERE a.chat_id = k.chat_id) AS activated
            FROM known_groups k
            UNION
            SELECT a.chat_id, a.title, 1
            FROM activated_groups a
            WHERE a.chat_id NOT IN (SELECT chat_id FROM known_groups)
            ORDER BY activated DESC, title
        """).fetchall()
        conn.close()
        return [
            {"chat_id": r["chat_id"], "title": r["title"] or "未知群组", "activated": bool(r["activated"])}
            for r in rows
        ]
    except Exception as e:
        logger.error(f"get_all_groups 异常: {e}")
        return []
