"""
群组激活管理模块 — 动态激活/停用群组跑在哪个群里的开关
"""

import logging
from telegram import Update
from telegram.ext import ContextTypes

from config import ADMIN_IDS
from database import activate_group, deactivate_group, is_group_activated

logger = logging.getLogger(__name__)

def is_admin(user_id: int) -> bool:
    return user_id in ADMIN_IDS

async def cmd_activate(update: Update, context: ContextTypes.DEFAULT_TYPE):
    """
    /add 激活当前群组（仅限管理员）
    """
    message = update.message
    if not message:
        return
        
    chat = message.chat
    if chat.type not in ("group", "supergroup"):
        await message.reply_text("⚠️ 此命令只能在群组中使用。")
        return

    if not is_admin(message.from_user.id):
        return

    if is_group_activated(chat.id):
        await message.reply_text("✅ 当前群组已经激活过了。")
        return

    if activate_group(chat.id, chat.title or "未知群组"):
        await message.reply_text(
            f"🚀 **激活成功！**\n\n"
            f"当前群组已启用 BarkBot 推送功能。\n"
            f"现在群组成员在此群聊天中 `@绑定了身份的同事` 即可弹出推送按钮。",
            parse_mode="Markdown"
        )
    else:
        await message.reply_text("⚠️ 数据库写入失败，请检查后台日志。")

async def cmd_deactivate(update: Update, context: ContextTypes.DEFAULT_TYPE):
    """
    /del 取消激活当前群组（仅限管理员）
    """
    message = update.message
    if not message:
        return

    chat = message.chat
    if chat.type not in ("group", "supergroup"):
        await message.reply_text("⚠️ 此命令只能在群组中使用。")
        return

    if not is_admin(message.from_user.id):
        return

    if not is_group_activated(chat.id):
        await message.reply_text("⚠️ 当前群组未激活，无需停用。")
        return

    if deactivate_group(chat.id):
        await message.reply_text("⛔ **已停用！**\n\n本群组已关闭 BarkBot 监听。", parse_mode="Markdown")
    else:
        await message.reply_text("⚠️ 停用失败，请检查后台日志。")
