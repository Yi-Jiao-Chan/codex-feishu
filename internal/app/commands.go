package app

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"time"

	"codex-feishu/internal/config"
	"codex-feishu/internal/creation"
	"codex-feishu/internal/feishu"
	"codex-feishu/internal/rules"
	"codex-feishu/internal/store"
	messages "codex-feishu/internal/sync"
)

// Commands performs local work only in Handle. DispatchOne consumes its durable
// reply outbox; native task RPCs remain exclusively in the submission actor.
type Commands struct {
	Store         *store.Store
	Config        config.Config
	Wake          func(string)
	Now           func() time.Time
	BeginDelivery func(context.Context, store.CommandReply) (context.Context, func(), error)
}

func (c Commands) now() time.Time {
	if c.Now != nil {
		return c.Now()
	}
	return time.Now()
}

func commandContains(ids []string, id string) bool {
	for _, candidate := range ids {
		if candidate == id {
			return true
		}
	}
	return false
}

func (c Commands) Handle(ctx context.Context, in InboundCommand) error {
	if c.Store == nil {
		return errors.New("commands require durable storage")
	}
	operator := c.Config.Operator(in.UserID)
	recipient := commandContains(c.Config.Notifications.TargetOpenIDs, in.UserID)
	if !operator && !recipient {
		return nil
	} // Strangers receive no spam response.
	saved, err := c.Store.CommandReply(ctx, c.Config.Host.ID, c.Config.Feishu.AppID, in.MessageID)
	if err == nil {
		if saved.UserID != in.UserID || saved.ChatID != in.ChatID || saved.ChatType != in.ChatType {
			return store.ErrConflict
		}
		if saved.ThreadID != "" && c.Wake != nil {
			c.Wake(saved.ThreadID)
		}
		return nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	now := c.now()
	req := store.CommandRequest{HostID: c.Config.Host.ID, AppID: c.Config.Feishu.AppID, MessageID: in.MessageID, ChatID: in.ChatID, ChatType: in.ChatType, UserID: in.UserID, ThreadID: in.ThreadID, SourceRootID: in.SourceRootID, SourceThreadID: in.SourceThreadID, Operators: c.Config.Access.OperatorOpenIDs, NotificationTargets: c.Config.Notifications.TargetOpenIDs, AllowedRoots: c.Config.Discovery.AllowedRoots}
	req.CreationEnabled = c.Config.Creation.Enabled
	req.OwnerOpenID, req.FilePreviewEnabled = c.Config.Access.OwnerOpenID, c.Config.FilePreview.Enabled
	fields := strings.Fields(in.Text)
	command := ""
	if len(fields) > 0 {
		command = fields[0]
	}
	feedback := func(text string) { req.Kind, req.Feedback = "feedback", text }
	switch command {
	case "/allow":
		switch {
		case !operator || in.UserID != c.Config.Access.OwnerOpenID:
			feedback("只有部署所有者可以授权群成员。")
		case in.ChatType != "group" || !in.BotMentioned || len(in.MentionedUsers) != 1 || !config.ValidOpenID(in.MentionedUsers[0]):
			feedback("请在需要授权的群里发送 @机器人 /allow @某位成员，每次授权一人。")
		default:
			req.Kind, req.GroupOperatorOpenID = "allow_group_operator", in.MentionedUsers[0]
		}
	case "/model":
		if !operator {
			feedback("会话设置仅限操作者修改或查看。")
			break
		}
		if in.ThreadID == "" || in.ChatType != "group" {
			feedback("请在对应的已绑定任务群或任务话题中使用 /model。")
			break
		}
		if len(fields) != 1 {
			feedback("发送 /model 打开设置卡片，在卡片中选择模型、思考强度和 Fast，再点击保存。")
			break
		}
		req.Kind = "model_settings"
	case "/preview":
		if len(fields) != 1 {
			feedback("请使用 /preview 获取文件预览口令，不需要参数。")
			break
		}
		if in.ChatType != "p2p" {
			feedback("请私聊机器人发送 /preview 获取文件预览口令。")
			break
		}
		if !operator || in.UserID != c.Config.Access.OwnerOpenID {
			feedback("文件预览口令仅限部署所有者私聊获取。")
			break
		}
		if !c.Config.FilePreview.Enabled {
			feedback("本部署尚未启用文件网页预览。")
			break
		}
		secret, err := c.Config.FilePreviewSecret()
		if err != nil {
			feedback("文件预览口令当前不可读取，请在服务器检查预览配置。")
			break
		}
		req.Kind, req.PreviewAccessCode = "preview", secret
	case "/mute-dir", "/unmute-dir":
		if !operator {
			feedback("目录设置仅限操作者修改。")
			break
		}
		parsed, err := rules.ParseDirectoryCommand(in.Text)
		if err != nil {
			feedback("目录命令无效。请使用 /mute-dir /绝对目录 [--recursive]、/unmute-dir /绝对目录 [--recursive] 或 /mute-dir list；目录须存在。")
			break
		}
		req.Kind, req.Directory = "directory", parsed
		if parsed.Action != rules.DirectoryList {
			for _, configured := range c.Config.Discovery.AllowedRoots {
				root, err := rules.CanonicalDirectory(configured)
				if err != nil {
					feedback("已授权目录当前不可用，未修改规则。")
					break
				}
				req.ScopeRoots = append(req.ScopeRoots, root)
			}
			if req.Kind == "feedback" {
				break
			}
			scope, err := rules.ResolveScope(ctx, parsed.Rule.Path, req.ScopeRoots)
			if err != nil || !scope.Allowed {
				feedback("该目录不可用或不在已授权项目范围内，未修改规则。")
				break
			}
			req.DirectoryScope = scope
		}
	case "/notify":
		if !recipient {
			feedback("你不在本部署的通知接收者列表中，不能修改通知设置。")
			break
		}
		p, err := c.Store.NotificationPolicy(ctx, req.AppID, in.UserID)
		if err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				feedback("通知策略尚未初始化，请联系操作者。")
				break
			}
			return err
		}
		parsed, err := rules.ParseNotificationCommand(in.Text, now, p.Timezone)
		if err != nil {
			feedback("通知命令无效。支持 /notify at off、on、snooze 2h、until YYYY-MM-DD HH:mm、quiet HH:mm-HH:mm、quiet off、status；只修改你自己的设置。")
			break
		}
		req.Kind, req.Notification, req.NotificationTimezone = "notify", parsed, p.Timezone
	case "/stop", "/continue":
		if !operator {
			feedback("任务控制仅限操作者使用。")
			break
		}
		if len(fields) != 1 {
			feedback("任务控制命令不接受参数，请使用 /stop 或 /continue。")
			break
		}
		if in.ThreadID == "" || in.ChatType != "group" {
			feedback("请在 Codex App 发起任务，并在对应的已绑定任务群中使用 /stop 或 /continue；这里不创建新任务。")
			break
		}
		req.Kind = strings.TrimPrefix(command, "/")
	case creation.ThreadSessionCommand:
		switch {
		case !operator:
			feedback("创建话题会话仅限操作者使用。")
		case !c.Config.Creation.Enabled || !c.Config.Creation.TopicsEnabled:
			feedback("本部署尚未启用话题会话创建。")
		default:
			feedback("请在有权限的飞书话题内 @机器人，发送 /thread-session [任务内容]。")
		}
	case "/help":
		if len(fields) > 2 {
			feedback("用法：/help 查看全部指令；/help 指令名 查看具体用法，例如 /help model 或 /help /notify。")
		} else {
			req.Kind = "help"
			if len(fields) == 2 {
				req.HelpTopic = fields[1]
			}
		}
	default:
		req.Kind = "help"
	}
	if in.Unsupported {
		if c.Config.Attachments.Enabled {
			feedback("本条未提交：附件类型或图文结构暂不支持。可发送静态 PNG/JPEG/WebP 图片、普通文件，或包含 @ 的文字图文；文件夹、音视频和合并转发暂不支持。")
		} else {
			feedback("暂时仅支持文字和纯文字富文本，请将内容以文字发送。")
		}
	}
	if in.RouteFeedback != "" {
		feedback(in.RouteFeedback)
	}
	r, _, err := c.Store.ApplyLocalCommand(ctx, req, now)
	if err != nil {
		return err
	}
	if r.ThreadID != "" && c.Wake != nil {
		c.Wake(r.ThreadID)
	}
	return nil
}

// DispatchOne delivers command replies and compatibility notices. The UUID and
// card are committed before sending. Only definite rate-limit rejections
// reopen delivery.
func (c Commands) DispatchOne(ctx context.Context, gateway messages.MessageGateway) (bool, error) {
	if c.Store == nil || gateway == nil {
		return false, errors.New("command delivery requires storage and gateway")
	}
	confirmed, readbackErr := reconcileFeedbackCard(ctx, c.Store, gateway, "command", c.Config.Host.ID, c.Config.Feishu.AppID, "", c.now().UnixMilli())
	if confirmed {
		return true, readbackErr
	}
	if c.BeginDelivery != nil {
		candidates, err := c.Store.CommandReplyCandidates(ctx, c.Config.Host.ID, c.now().UnixMilli(), 64)
		if err != nil {
			return false, err
		}
		var refused error
		for _, candidate := range candidates {
			if err := ctx.Err(); err != nil {
				return false, err
			}
			opctx, release, err := c.BeginDelivery(ctx, candidate)
			if err != nil || opctx == nil || release == nil || opctx.Err() != nil {
				if release != nil {
					release()
				}
				refused = errors.New("command delivery authorization unavailable")
				continue
			}
			wrote, err := func() (bool, error) {
				defer release()
				r, claimed, err := c.Store.ClaimCommandReplyCandidate(opctx, candidate, c.now().UnixMilli())
				if err != nil || !claimed {
					return false, err
				}
				return c.dispatchClaimedReply(opctx, gateway, r)
			}()
			if wrote || err != nil {
				return wrote, err
			}
		}
		if readbackErr != nil {
			return false, readbackErr
		}
		return false, refused
	}
	r, claimed, err := c.Store.ClaimCommandReply(ctx, c.Config.Host.ID, c.now().UnixMilli())
	if err != nil {
		return false, err
	}
	if !claimed {
		return false, readbackErr
	}
	return c.dispatchClaimedReply(ctx, gateway, r)
}

func (c Commands) dispatchClaimedReply(ctx context.Context, gateway messages.MessageGateway, r store.CommandReply) (bool, error) {
	// Revocation after claim leaves dispatching for conservative recovery; no
	// request may be issued under an already canceled delivery scope.
	if err := ctx.Err(); err != nil {
		return true, err
	}
	// A queued credential reply must remain private and authorized after a
	// configuration reload, even if its original request was already accepted.
	if r.Kind == "preview" && (!c.Config.FilePreview.Enabled || r.ChatType != "p2p" || r.ThreadID != "" ||
		r.UserID != c.Config.Access.OwnerOpenID || !c.Config.Operator(r.UserID)) {
		return true, c.Store.FinishCommandReply(ctx, r.ID, "rejected", "")
	}
	var remoteID string
	var sendErr error
	if r.Kind == store.CompatibilityNoticeKind {
		if r.HostID != c.Config.Host.ID || r.AppID != c.Config.Feishu.AppID || r.ChatType != "p2p" || r.ThreadID != "" ||
			r.ChatID != r.UserID || r.UserID != c.Config.Access.OwnerOpenID || !config.ValidOpenID(r.UserID) || legacyVersionNotice(r.Card) {
			return true, c.Store.FinishCommandReply(ctx, r.ID, "rejected", "")
		}
		remoteID, sendErr = gateway.SendCard(ctx, "open_id", r.UserID, r.Card, r.ID)
	} else {
		remoteID, sendErr = replyFollowAttempt(ctx, c.Store, gateway, r.ID, r.HostID, r.ThreadID, r.ChatID, r.MessageID, r.Card)
	}
	if errors.Is(sendErr, messages.ErrTopicRootIncomplete) {
		return true, c.Store.DeferCommandReplyAttempt(ctx, r.ID, max(c.now().UnixMilli(), r.DispatchedAtMS), 1000)
	}
	var limited *feishu.RateLimited
	if errors.As(sendErr, &limited) {
		at := c.now().UnixMilli()
		if at < r.DispatchedAtMS {
			at = r.DispatchedAtMS
		}
		delay := limited.RetryAfter.Milliseconds()
		if delay < 1000 {
			delay = 1000
		}
		return true, c.Store.DeferCommandReplyAttempt(ctx, r.ID, at, delay)
	}
	state := "confirmed"
	if sendErr != nil || remoteID == "" {
		state, remoteID = "unknown", ""
		var rejected *feishu.Rejected
		if errors.As(sendErr, &rejected) || errors.Is(sendErr, messages.ErrTopicRootGone) {
			state = "rejected"
		}
	}
	if err := c.Store.FinishCommandReply(ctx, r.ID, state, remoteID); err != nil {
		return true, err
	}
	return true, nil
}
