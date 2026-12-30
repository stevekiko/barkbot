"""
群组管理模块

  - 群内命令 /add、/del：激活 / 停用当前群组
  - 私聊管理面板「群组管理」：查看 Bot 已加入的全部群组，启用 / 停用推送、退出群组
  - 监听 Bot 自身的入群 / 退群事件，维护已加入群组列表
"""

import logging
from telegram import InlineKeyboardButton, InlineKeyboardMarkup, Update
from telegram.error import BadRequest, Forbidden
from telegram.ext import ContextTypes

from config import ADMIN_IDS, ALLOWED_GROUPS
from database import (
    activate_group, deactivate_group, is_group_activated,
    upsert_known_group, forget_group, get_all_groups,
)
from handlers.notify import forget_seen_group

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


# ──────────────── 群组管理面板（私聊 Bot） ────────────────

def _is_env_allowed(chat_id: int) -> bool:
    """群组是否写在 .env 的 ALLOWED_GROUPS 白名单里（固定启用，面板里无法停用）"""
    return chat_id in ALLOWED_GROUPS


def _back_to_groups_markup() -> InlineKeyboardMarkup:
    return InlineKeyboardMarkup([
        [InlineKeyboardButton("⬅️ 返回群组列表", callback_data="menu:groups")]
    ])


async def track_bot_membership(update: Update, context: ContextTypes.DEFAULT_TYPE):
    """
    监听 Bot 自身的入群 / 退群事件，维护「已加入的群组」列表

    被拉进群 → 登记；被移出 / 退群 → 移除并取消激活
    """
    change = update.my_chat_member
    if not change:
        return
    chat = change.chat
    if chat.type not in ("group", "supergroup"):
        return

    status = change.new_chat_member.status
    if status in ("left", "kicked"):
        forget_group(chat.id)
        forget_seen_group(chat.id)
        logger.info(f"Bot 已离开群组: {chat.title} (ID: {chat.id})")
    else:
        upsert_known_group(chat.id, chat.title or "未知群组")
        logger.info(f"Bot 已加入群组: {chat.title} (ID: {chat.id})")


async def track_group_migration(update: Update, context: ContextTypes.DEFAULT_TYPE):
    """普通群升级为超级群时 chat_id 会变，把记录和激活状态迁移到新 ID"""
    message = update.message
    if not message or not message.migrate_to_chat_id:
        return
    old_id, new_id = message.chat.id, message.migrate_to_chat_id
    title = message.chat.title or "未知群组"
    was_activated = is_group_activated(old_id)
    forget_group(old_id)
    forget_seen_group(old_id)
    upsert_known_group(new_id, title)
    if was_activated:
        activate_group(new_id, title)
    logger.info(f"群组已升级为超级群: {title} ({old_id} → {new_id})")


async def show_group_list(update: Update, context: ContextTypes.DEFAULT_TYPE):
    """群组管理首页 — 列出 Bot 已加入的全部群组及启用状态"""
    query = update.callback_query
    await query.answer()
    if not is_admin(query.from_user.id):
        return

    groups = get_all_groups()
    if not groups:
        await query.edit_message_text(
            "👥 群组管理\n\n"
            "暂无群组记录。\n\n"
            "把 Bot 拉进群后会自动出现在这里；"
            "Bot 之前就在的群，等群里有人发一条消息后也会出现。",
            reply_markup=InlineKeyboardMarkup([
                [InlineKeyboardButton("🔄 刷新", callback_data="menu:groups")],
                [InlineKeyboardButton("⬅️ 返回主菜单", callback_data="menu:back")],
            ]),
        )
        return

    active = sum(1 for g in groups if g["activated"] or _is_env_allowed(g["chat_id"]))
    text = (
        f"👥 群组管理\n\n"
        f"已加入 {len(groups)} 个群组，其中 {active} 个已启用推送。\n"
        f"✅ 已启用　⚪ 未启用\n\n"
        f"点击群组进行管理："
    )
    buttons = []
    for g in groups:
        on = g["activated"] or _is_env_allowed(g["chat_id"])
        buttons.append([
            InlineKeyboardButton(
                f"{'✅' if on else '⚪'} {g['title']}",
                callback_data=f"grp:view:{g['chat_id']}",
            )
        ])
    buttons.append([InlineKeyboardButton("🔄 刷新", callback_data="menu:groups")])
    buttons.append([InlineKeyboardButton("⬅️ 返回主菜单", callback_data="menu:back")])
    try:
        await query.edit_message_text(text, reply_markup=InlineKeyboardMarkup(buttons))
    except BadRequest as e:
        # 点「刷新」但内容没变化时 Telegram 会报 not modified，忽略即可
        if "not modified" not in str(e).lower():
            raise


async def _render_group_detail(query, context, chat_id: int, notice: str = ""):
    """渲染单个群组的详情页"""
    title = next((g["title"] for g in get_all_groups() if g["chat_id"] == chat_id), None)

    # 向 Telegram 实时查询，确认 Bot 还在群里，并刷新群名 / 人数
    in_group = True
    member_count = None
    try:
        chat = await context.bot.get_chat(chat_id)
        if chat.title and chat.title != title:
            title = chat.title
            upsert_known_group(chat_id, title)
        member_count = await context.bot.get_chat_member_count(chat_id)
    except (Forbidden, BadRequest):
        in_group = False
    except Exception as e:
        # 网络抖动等情况：不下结论，照常显示已保存的信息
        logger.warning(f"查询群组 {chat_id} 信息失败: {e}")

    if title is None and not in_group:
        await query.edit_message_text("⚠️ 该群组记录已不存在。", reply_markup=_back_to_groups_markup())
        return

    env_fixed = _is_env_allowed(chat_id)
    activated = is_group_activated(chat_id)
    if env_fixed:
        status = "✅ 已启用（.env 白名单固定）"
    elif activated:
        status = "✅ 已启用"
    else:
        status = "⚪ 未启用"

    lines = [f"👥 {title or '未知群组'}", "", f"ID: {chat_id}", f"推送: {status}"]
    if member_count is not None:
        lines.append(f"人数: {member_count}")
    if not in_group:
        lines.append("\n⚠️ Bot 已不在该群组中，可以移除这条记录。")
    if notice:
        lines.append(f"\n{notice}")

    buttons = []
    if not in_group:
        buttons.append([InlineKeyboardButton("🗑 移除记录", callback_data=f"grp:forget:{chat_id}")])
    else:
        if env_fixed:
            pass  # 白名单里的群由 .env 控制，面板不提供开关
        elif activated:
            buttons.append([InlineKeyboardButton("⛔ 停用推送", callback_data=f"grp:off:{chat_id}")])
        else:
            buttons.append([InlineKeyboardButton("🚀 启用推送", callback_data=f"grp:on:{chat_id}")])
        buttons.append([InlineKeyboardButton("🚪 退出群组", callback_data=f"grp:leave:{chat_id}")])
    buttons.append([InlineKeyboardButton("⬅️ 返回群组列表", callback_data="menu:groups")])

    await query.edit_message_text("\n".join(lines), reply_markup=InlineKeyboardMarkup(buttons))


async def group_callback(update: Update, context: ContextTypes.DEFAULT_TYPE):
    """处理群组管理面板的所有按钮回调（grp:<动作>:<chat_id>）"""
    query = update.callback_query
    await query.answer()
    if not is_admin(query.from_user.id):
        return

    try:
        _, action, raw_id = query.data.split(":", 2)
        chat_id = int(raw_id)
    except ValueError:
        return

    if action == "view":
        await _render_group_detail(query, context, chat_id)

    elif action == "on":
        title = next((g["title"] for g in get_all_groups() if g["chat_id"] == chat_id), "未知群组")
        ok = activate_group(chat_id, title)
        await _render_group_detail(
            query, context, chat_id,
            notice="🚀 已启用推送。" if ok else "⚠️ 启用失败，请检查后台日志。",
        )

    elif action == "off":
        deactivate_group(chat_id)
        await _render_group_detail(query, context, chat_id, notice="⛔ 已停用推送。")

    elif action == "leave":
        # 退群不可撤销（需要重新被拉进群），先二次确认
        title = next((g["title"] for g in get_all_groups() if g["chat_id"] == chat_id), "未知群组")
        await query.edit_message_text(
            f"🚪 确定让 Bot 退出群组「{title}」吗？\n\n"
            f"退出后该群的推送会停用，要恢复需要重新把 Bot 拉进群。",
            reply_markup=InlineKeyboardMarkup([
                [
                    InlineKeyboardButton("✅ 确定退出", callback_data=f"grp:leaveyes:{chat_id}"),
                    InlineKeyboardButton("❌ 取消", callback_data=f"grp:view:{chat_id}"),
                ]
            ]),
        )

    elif action == "leaveyes":
        try:
            await context.bot.leave_chat(chat_id)
        except (Forbidden, BadRequest):
            pass  # Bot 本来就不在群里了，直接清理记录
        except Exception as e:
            logger.error(f"退出群组 {chat_id} 失败: {e}")
            await query.edit_message_text(
                "⚠️ 退出群组失败，请稍后重试。", reply_markup=_back_to_groups_markup()
            )
            return
        forget_group(chat_id)
        forget_seen_group(chat_id)
        await query.edit_message_text("✅ 已退出该群组。", reply_markup=_back_to_groups_markup())

    elif action == "forget":
        forget_group(chat_id)
        forget_seen_group(chat_id)
        await query.edit_message_text("🗑 已移除该群组记录。", reply_markup=_back_to_groups_markup())
