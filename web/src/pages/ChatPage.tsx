import { useCallback, useEffect, useMemo, useRef, useState } from 'react'
import type { Event, Message } from '@ag-ui/client'
import { Link, useNavigate } from 'react-router'
import {
  CircleAlertIcon,
  FlaskConicalIcon,
  LogOutIcon,
  MenuIcon,
  MoreHorizontalIcon,
  PenLineIcon,
  PlusIcon,
  SendIcon,
  SettingsIcon,
  SquareIcon,
} from 'lucide-react'
import { fetchAgentSessions, type AgentSessionMeta } from '../api/agentSessions'
import { logout } from '../api/session'
import { createChatAgent } from '../agui/agent'
import { cancelRun } from '../agui/cancel'
import { fetchPendingConfirmations } from '../agui/confirmation'
import {
  consumeDialogueHistory,
  createDialogueQuestion,
  fetchDialogueHistory,
  fetchDialogueThreads,
  fetchDialogueTree,
  forkGroupOf,
  mainlineQuestions,
  renameDialogueThread,
  switchDialogueMainline,
  type DialogueNodeDTO,
  type DialogueThreadMeta,
  type DialogueTree,
} from '../agui/dialogue'
import {
  applyChatEvent,
  initialChatState,
  isQuestionMessage,
  settleChatState,
  type ChatState,
  type MessageItem,
} from '../agui/events'
import { fetchHistorySnapshot } from '../agui/history'
import { newId } from '../agui/ids'
import {
  buildThinkingForwardedProps,
  loadThinkingPreference,
  saveThinkingPreference,
  type ThinkingLevel,
} from '../agui/thinking'
import { buildToolboxForwardedProps } from '../agui/toolboxPrefs'
import { getUser } from '../auth/store'
import { GrapeMark } from '../ui/icons'
import { ConfirmationCard } from './chat/ConfirmationCard'
import { ForkNavigator } from './chat/ForkNavigator'
import { MessageList } from './chat/MessageList'
import { QuestionEditor } from './chat/QuestionEditor'
import { QuestionNavigator } from './chat/QuestionNavigator'
import { ThinkingPicker } from './chat/ThinkingPicker'
import { ToolboxPanel } from './chat/ToolboxPanel'
import { Alert, AlertDescription } from '@/components/ui/alert'
import {
  AlertDialog,
  AlertDialogAction,
  AlertDialogCancel,
  AlertDialogContent,
  AlertDialogDescription,
  AlertDialogFooter,
  AlertDialogHeader,
  AlertDialogTitle,
} from '@/components/ui/alert-dialog'
import { AccentPicker } from '@/components/accent-picker'
import { Badge } from '@/components/ui/badge'
import { Button } from '@/components/ui/button'
import {
  Dialog,
  DialogContent,
  DialogDescription,
  DialogFooter,
  DialogHeader,
  DialogTitle,
} from '@/components/ui/dialog'
import {
  DropdownMenu,
  DropdownMenuContent,
  DropdownMenuItem,
  DropdownMenuSeparator,
  DropdownMenuTrigger,
} from '@/components/ui/dropdown-menu'
import { Input } from '@/components/ui/input'
import { ModeToggle } from '@/components/mode-toggle'
import { Separator } from '@/components/ui/separator'
import { Textarea } from '@/components/ui/textarea'

// 待确认列表的低频兜底轮询周期：覆盖页面加载与运行间隙之外的漂移
// （如另一端决定、恢复路径孤儿确认）。运行结束与切换会话会立即查询，
// 不依赖该定时器。
const PENDING_POLL_INTERVAL_MS = 30_000

// 会话活动探测周期：子 agent 任务完成后的回送由服务端发起唤醒运行（父
// 会话空闲时没有来自浏览器的请求级 SSE 连接），页面靠会话元数据的
// updatedAt 变化发现新活动并重拉主线快照，避免停留在旧视图直到手动刷新。
// 只在树化会话空闲时探测，轮询只读会话列表元数据。
const THREAD_ACTIVITY_POLL_INTERVAL_MS = 5_000

// 决定后历史收敛的重拉节奏：确认沿 ack 落定后，续跑产物要等服务端写
// 回快照才能拉到；按先密后疏的间隔重拉，相邻两轮一致（快照已稳定）
// 或达轮次上限即停。
const HISTORY_CONVERGENCE_DELAYS_MS = [1_000, 2_000, 2_000, 3_000, 3_000]

// 贴底判定的容差：滚动位置距底部不超过该像素即视为「停在底部」，流式
// 增量继续跟随；用户向上翻阅后不再抢滚动位置。
const SCROLL_BOTTOM_THRESHOLD_PX = 32

// sessionTitle 由会话元数据推导展示标题：有业务名（首问截断生成或用户
// 改名）即展示名称，无名字的存量会话回退短 ID，不伪造语义。
function sessionTitle(session: { id: string; name?: string }): string {
  const name = session.name?.trim()
  return name ? name : `会话 ${session.id.slice(0, 8)}`
}

function formatTime(iso: string): string {
  const t = new Date(iso)
  return Number.isNaN(t.getTime()) ? iso : t.toLocaleString()
}

// ChatPage 对话页：流式问答（AG-UI POST SSE）、工具调用事件、
// tool_confirmation 确认卡、取消与会话（thread）切换。所有模型/工具
// 内容经 events reducer 折叠后以纯文本渲染（sanitize 口径见 MessageList）。
export function ChatPage() {
  const navigate = useNavigate()
  const user = getUser()
  const [threadId, setThreadId] = useState(() => newId('thread'))
  const [chat, setChat] = useState<ChatState>(initialChatState)
  const [input, setInput] = useState('')
  const [historyError, setHistoryError] = useState<string | null>(null)
  const [sessions, setSessions] = useState<AgentSessionMeta[]>([])
  const [dialogueThreads, setDialogueThreads] = useState<DialogueThreadMeta[]>([])
  const [sessionsError, setSessionsError] = useState<string | null>(null)
  // renameTarget 是重命名弹窗的目标会话；null 即弹窗关闭。尚无名称行的
  // 存量会话改名会 404，只在已带业务名的会话上提供入口。
  const [renameTarget, setRenameTarget] = useState<{ id: string } | null>(null)
  // mobileSidebar 控制窄屏（<md）下的会话侧栏抽屉：桌面侧栏常驻，窄屏
  // 以遮罩抽屉弹出；切换会话/新建即收起。
  const [mobileSidebar, setMobileSidebar] = useState(false)
  useEffect(() => {
    setMobileSidebar(false)
  }, [threadId])
  const [renameValue, setRenameValue] = useState('')
  const [renameError, setRenameError] = useState<string | null>(null)
  const [renameBusy, setRenameBusy] = useState(false)
  // dialogue 是当前会话的对话树（可重编辑提问）：null 即存量无树会话
  // （保持既有行为：不建树、不注入分支 key、历史走既有快照端点）。
  const [dialogue, setDialogue] = useState<DialogueTree | null>(null)
  const [forkBusy, setForkBusy] = useState(false)
  const [logoutOpen, setLogoutOpen] = useState(false)
  // thinkingLevel 是思考强度的本地偏好：每次运行经 forwardedProps 下发，
  // 后端据此覆盖本次运行的模型生成配置。
  const [thinkingLevel, setThinkingLevel] = useState(loadThinkingPreference)

  const changeThinkingLevel = (level: ThinkingLevel) => {
    setThinkingLevel(level)
    saveThinkingPreference(level)
  }

  // agentRef/runIdRef 持有进行中的运行；threadIdRef 供异步回调判定
  // 是否已切走会话（陈旧运行的回包不得写入新会话的状态）。
  const agentRef = useRef<ReturnType<typeof createChatAgent> | null>(null)
  const runIdRef = useRef<string | null>(null)
  const threadIdRef = useRef(threadId)
  threadIdRef.current = threadId
  // dialogueRef/editOfRef 供异步回调读取对话树与重编辑目标：重编辑在
  // 发送时消费一次（预填原文后点发送即建兄弟提问）。
  const dialogueRef = useRef<DialogueTree | null>(null)
  dialogueRef.current = dialogue
  const editOfRef = useRef<string | null>(null)
  // editIndexRef 是被编辑消息在 items 内的下标：发送时据此剪枝旧主线
  // 尾段（被编辑提问及其后的旧回答与后续轮次退出主线视图）。
  const editIndexRef = useRef(-1)
  // inlineEdit 是行内编辑态：原气泡替换为编辑器（原文预填），同一时刻
  // 至多一条；null 即无编辑态。
  const [inlineEdit, setInlineEdit] = useState<{
    messageId: string
    messageIndex: number
    nodeId: string
    text: string
  } | null>(null)
  // pollTimerRef 持有决定后历史收敛轮询的当前定时器：重复决定重置节奏，
  // 会话切换或卸载即时作废。
  const pollTimerRef = useRef<number | null>(null)
  // threadActivityRef 缓存各会话最近一次已知的会话元数据 updatedAt，供
  // 活动探测判定服务端是否产生了新活动；会话列表加载与活动刷新时同步。
  const threadActivityRef = useRef<Record<string, string>>({})
  const chatRunningRef = useRef(false)
  chatRunningRef.current = chat.running
  const inlineEditRef = useRef(inlineEdit)
  inlineEditRef.current = inlineEdit
  // historyAbortRef 持有主线过滤快照跟流的中止器：会话切换或卸载时中止
  // 跟流读取，避免跨会话写入。
  const historyAbortRef = useRef<AbortController | null>(null)
  // scrollRef 承载消息滚动区；inputRef 承载输入框（自适应增高）。
  const scrollRef = useRef<HTMLDivElement | null>(null)
  const inputRef = useRef<HTMLTextAreaElement | null>(null)
  // stickToBottomRef 记录用户是否停在底部：只有停底时才跟随流式增量，
  // 向上翻阅历史后不再被强行拉回；滚回底部或发送新消息即恢复跟随。
  const stickToBottomRef = useRef(true)

  // 消息 / 步骤 / 确认卡变化时贴底滚动：仅当用户停在底部时执行，避免
  // 阅读历史时被增量输出打断。
  useEffect(() => {
    const el = scrollRef.current
    if (el !== null && stickToBottomRef.current) {
      el.scrollTop = el.scrollHeight
    }
  }, [chat.items, chat.steps, chat.confirmations])

  // 输入框随内容自适应增高（封顶后内部滚动）。
  useEffect(() => {
    const el = inputRef.current
    if (el !== null) {
      el.style.height = 'auto'
      el.style.height = `${Math.min(el.scrollHeight, 160)}px`
    }
  }, [input])

  const refreshPending = useCallback(async (tid: string) => {
    try {
      const pending = await fetchPendingConfirmations(tid)
      if (threadIdRef.current !== tid) {
        return
      }
      // 服务端待确认列表是对账基准：整表替换，收敛流事件与兜底查询
      // 两路来源的去重问题。
      setChat((s) => ({ ...s, confirmations: pending }))
    } catch {
      // 兜底查询失败不打断对话：卡片仍可由流内 tool_confirmation 事件给出。
    }
  }, [])

  const clearHistoryPoll = useCallback(() => {
    if (pollTimerRef.current !== null) {
      window.clearTimeout(pollTimerRef.current)
      pollTimerRef.current = null
    }
  }, [])

  // convergeHistoryAfterDecision 在一次决定（含 404 失效）后按先密后疏
  // 重拉历史快照：相邻两轮一致或达上限即停；会话切走停止、运行中跳过、
  // 单轮失败静默。
  const convergeHistoryAfterDecision = useCallback(
    (tid: string) => {
      clearHistoryPoll()
      let last: string | null = null
      let round = 0
      const schedule = () => {
        pollTimerRef.current = window.setTimeout(pull, HISTORY_CONVERGENCE_DELAYS_MS[round])
        round += 1
      }
      const pull = () => {
        pollTimerRef.current = null
        if (threadIdRef.current !== tid) {
          return
        }
        if (runIdRef.current !== null) {
          if (round < HISTORY_CONVERGENCE_DELAYS_MS.length) {
            schedule()
          }
          return
        }
        void (dialogueRef.current !== null && dialogueRef.current.nodes.length > 0
          ? fetchDialogueHistory(tid)
          : fetchHistorySnapshot(tid))
          .then((items) => {
            if (threadIdRef.current !== tid) {
              return
            }
            const serialized = JSON.stringify(items)
            const stable = last !== null && last === serialized
            last = serialized
            setChat((s) => ({ ...s, items }))
            if (!stable && round < HISTORY_CONVERGENCE_DELAYS_MS.length) {
              schedule()
            }
          })
          .catch(() => {
            if (round < HISTORY_CONVERGENCE_DELAYS_MS.length) {
              schedule()
            }
          })
      }
      schedule()
    },
    [clearHistoryPoll],
  )

  // 会话列表：进入页面加载一次，发送消息后刷新（新会话入库后出现在列
  // 表）。对话树线程（threads 端点）与框架会话合并去重，最新活动在前；
  // threads 端点失败不阻塞侧栏（仅树化线程缺席）。
  const reloadSessions = useCallback(async () => {
    try {
      const [list, threads] = await Promise.all([
        fetchAgentSessions(),
        fetchDialogueThreads().catch(() => [] as DialogueThreadMeta[]),
      ])
      setSessions(list)
      setDialogueThreads(threads)
      setSessionsError(null)
      // 记录会话活动基线：后续活动探测以此判断 updatedAt 是否变化，避免
      // 把本次主动刷新刚刚看到的元数据再次当作新活动重拉快照。
      for (const session of list) {
        threadActivityRef.current[session.id] = session.updatedAt
      }
    } catch (err) {
      setSessionsError(err instanceof Error ? err.message : '会话列表加载失败')
    }
  }, [])

  // pollThreadActivity 探测当前树化会话的服务端新活动：taskrun 回送在父
  // 会话空闲时由服务端发起唤醒运行，页面没有对应的请求级 SSE 连接，靠
  // 会话元数据 updatedAt 变化发现并重拉主线快照；侧栏会话列表同步刷新
  // （活动时间与排序随之更新）。探测是旁路，失败静默、下一轮重试。
  const pollThreadActivity = useCallback(async (tid: string) => {
    if (runIdRef.current !== null || chatRunningRef.current || inlineEditRef.current !== null) {
      return
    }
    if (dialogueRef.current === null) {
      return
    }
    try {
      const list = await fetchAgentSessions()
      if (threadIdRef.current !== tid) {
        return
      }
      const meta = list.find((session) => session.id === tid)
      if (meta === undefined || threadActivityRef.current[tid] === meta.updatedAt) {
        return
      }
      const items = await fetchDialogueHistory(tid)
      if (threadIdRef.current !== tid || runIdRef.current !== null) {
        return
      }
      threadActivityRef.current[tid] = meta.updatedAt
      setChat((s) => ({ ...s, items }))
      setSessions(list)
    } catch {
      // 活动探测失败不打断对话，下一轮重试。
    }
  }, [])

  useEffect(() => {
    void reloadSessions()
  }, [reloadSessions])

  // openRename 打开改名弹窗并预填当前名称。
  const openRename = (session: { id: string; name?: string }) => {
    setRenameTarget({ id: session.id })
    setRenameValue(session.name ?? '')
    setRenameError(null)
  }

  // applyThreadName 把改名结果同步到两条列表来源，避免等待下一次列表
  // 刷新才更新侧栏。
  const applyThreadName = (id: string, name: string) => {
    setSessions((prev) => prev.map((item) => (item.id === id ? { ...item, name } : item)))
    setDialogueThreads((prev) => prev.map((item) => (item.id === id ? { ...item, name } : item)))
  }

  // submitRename 提交改名：trim 空白后为空即就地报错；服务端校验长度与
  // 归属（尚无名称行的会话 404）。
  const submitRename = async () => {
    if (renameTarget === null || renameBusy) {
      return
    }
    const name = renameValue.trim()
    if (name === '') {
      setRenameError('名称不能为空')
      return
    }
    setRenameBusy(true)
    setRenameError(null)
    try {
      await renameDialogueThread(renameTarget.id, name)
      applyThreadName(renameTarget.id, name)
      setRenameTarget(null)
    } catch (err) {
      setRenameError(err instanceof Error ? err.message : '改名失败')
    } finally {
      setRenameBusy(false)
    }
  }

  // 切换会话（含新建）：终止进行中的运行、跟流与决定后收敛轮询，重置
  // 对话态并拉一次历史与待确认列表。树化会话走主线过滤快照 + 跟流恢复：
  // 首个 MESSAGES_SNAPSHOT 即渲染历史；有在途运行（刷新/断连前已发起、
  // 仍在服务端继续的运行）时服务端紧随下发真实 RUN_STARTED，并自运行起
  // 点整轮重放事件直到真实终态——刷新后的输出据此恢复，不依赖原连接。
  // 树为空即存量会话走既有快照端点；取树失败按存量降级。
  useEffect(() => {
    agentRef.current?.abortRun()
    agentRef.current = null
    runIdRef.current = null
    editOfRef.current = null
    setInlineEdit(null)
    clearHistoryPoll()
    historyAbortRef.current?.abort()
    const historyAbort = new AbortController()
    historyAbortRef.current = historyAbort
    // 换会话回到「跟随底部」：新会话的历史与后续输出都应贴底呈现。
    stickToBottomRef.current = true
    setChat(initialChatState())
    setHistoryError(null)
    setDialogue(null)
    let cancelled = false
    fetchDialogueTree(threadId)
      .then((tree) => {
        if (cancelled) {
          return undefined
        }
        const loaded = tree.nodes.length > 0 ? tree : null
        setDialogue(loaded)
        if (loaded === null) {
          return fetchHistorySnapshot(threadId).then((items) => {
            // 快照仅在对话仍为空时整体应用：用户在快照回传前已发言（本
            // 地已有消息）则以本地为准，避免回包覆盖正在进行的输入。
            if (!cancelled) {
              setChat((s) => (s.items.length === 0 ? { ...s, items } : s))
            }
            return undefined
          })
        }
        return consumeDialogueHistory(
          threadId,
          {
            onSnapshot: (items) => {
              if (!cancelled) {
                setChat((s) => (s.items.length === 0 ? { ...s, items } : s))
              }
            },
            onEvent: (event) => {
              if (cancelled) {
                return
              }
              setChat((s) => {
                const next = applyChatEvent(s, event)
                // 跟流增量说明在途输出仍在进行：终态事件（含 running 收
                // 口）按 reducer 语义生效，其余事件保持 running 以阻止
                // 运行中发送（服务端会以并发冲突拒绝）。
                if (event.type === 'RUN_FINISHED' || event.type === 'RUN_ERROR') {
                  return next
                }
                return next.running ? next : { ...next, running: true }
              })
            },
          },
          historyAbort.signal,
        ).then(() => {
          // 流关闭（在途运行终态、服务端跟流超时或无在途运行）：恢复可
          // 发送，并兜底收口仍在增量中的项。
          if (!cancelled) {
            setChat(settleChatState)
          }
        })
      })
      .catch((err: unknown) => {
        if (!cancelled && !historyAbort.signal.aborted) {
          setHistoryError(err instanceof Error ? err.message : '历史加载失败')
          // 跟流读取 reject（断网等）前 onEvent 可能已把 running 置 true：
          // 只报错不收口会让发送被永久锁死、取消按钮空转。树加载或一次
          // 性快照失败时 running 本就为 false，收口是幂等操作。
          setChat(settleChatState)
        }
      })
    void refreshPending(threadId)
    return () => {
      cancelled = true
      clearHistoryPoll()
    }
  }, [threadId, refreshPending, clearHistoryPoll])

  useEffect(() => {
    const timer = window.setInterval(() => {
      void refreshPending(threadIdRef.current)
    }, PENDING_POLL_INTERVAL_MS)
    return () => window.clearInterval(timer)
  }, [refreshPending])

  useEffect(() => {
    const timer = window.setInterval(() => {
      void pollThreadActivity(threadIdRef.current)
    }, THREAD_ACTIVITY_POLL_INTERVAL_MS)
    return () => window.clearInterval(timer)
  }, [pollThreadActivity])

  // refreshDialogueTree 重拉当前会话的对话树（发送/切换后刷新主线与
  // 分叉视图）；树为空的会话回落 null（存量形态）。
  const refreshDialogueTree = useCallback(async (tid: string) => {
    try {
      const tree = await fetchDialogueTree(tid)
      if (threadIdRef.current !== tid) {
        return
      }
      setDialogue(tree.nodes.length > 0 ? tree : null)
    } catch {
      // 树刷新失败不打断对话：沿用上一次树状态。
    }
  }, [])

  const send = async (overrideText?: string) => {
    const text = (overrideText ?? input).trim()
    if (text === '' || chat.running) {
      return
    }
    if (overrideText === undefined) {
      setInput('')
    }
    // 发送即恢复跟随：新消息与其输出应贴底可见，即使此前在翻阅历史。
    stickToBottomRef.current = true
    const tid = threadId
    // 对话树路径判定：树化会话，或全新会话（尚未入库、首个提问即根节
    // 点）。存量无树会话保持既有行为（不建树、不注入分支 key）。
    const treeThread =
      (dialogueRef.current !== null && dialogueRef.current.nodes.length > 0) ||
      (!sessions.some((s) => s.id === tid) && dialogueThreads.every((t) => t.id !== tid))
    // 重编辑目标由行内编辑器提交时写入（底部输入发送不受影响）；消费
    // 一次即失效。editIndex 是被编辑消息在 items 内的下标。
    const editOf = editOfRef.current
    const editIndex = editIndexRef.current
    editOfRef.current = null
    editIndexRef.current = -1
    let nodeId: string | null = null
    if (treeThread) {
      try {
        nodeId = (await createDialogueQuestion(tid, text, editOf ?? undefined)).nodeId
      } catch (err) {
        setChat((s) => ({
          ...s,
          error: err instanceof Error ? err.message : '创建提问失败',
        }))
        return
      }
    }
    const userMessage: MessageItem = { kind: 'message', id: newId('msg'), role: 'user', content: text }
    setChat((s) => {
      // 重编辑：新提问接管其分叉组的主线选择，被编辑提问及其后的主线
      // 尾段（旧回答与后续轮次）整体退出主线视图——本地先剪枝再追加，
      // 流式回答落在剪枝后的主线尾部，与服务端重投影一致（刷新前后
      // 视图相同，不出现新回答挂旧子树）。
      const base = editOf !== null && editIndex >= 0 ? s.items.slice(0, editIndex) : s.items
      return { ...s, items: [...base, userMessage], running: true, error: null }
    })

    const agent = createChatAgent({ threadId: tid })
    // 服务端消息契约：Message.Name ∈ {"user", "taskrun"}。用户主动发送
    // 显式标记 'user'，与子 agent 任务结果回送的 'taskrun' 区分（历史与
    // 实时路径按 name 区分提示框与用户气泡的渲染）。
    const message: Message = { id: userMessage.id, role: 'user', name: 'user', content: text }
    agent.addMessage(message)
    agentRef.current = agent
    const runId = newId('run')
    runIdRef.current = runId

    // 思考强度与会话工具覆盖随运行下发：本次运行内的全部模型调用按同一
    // 取值覆盖，切换只影响后续运行；两者均为浏览器本地 per-thread 偏好，
    // 无覆盖时不下发键。树化会话再下发 dialogue.nodeId，服务端据此注入
    // 分支 filter key（事件分支与上下文裁剪的分叉依据）。
    const forwardedProps: Record<string, unknown> = {
      ...buildThinkingForwardedProps(thinkingLevel),
      ...buildToolboxForwardedProps(tid),
    }
    if (nodeId !== null) {
      forwardedProps.dialogue = { nodeId }
    }
    try {
      await agent.runAgent(
        { runId, forwardedProps },
        {
          onEvent: ({ event }) => {
            // 订阅器以擦除形态（BaseEvent）回调；reducer 的 default 分支
            // 忽略未知类型，此处断言回联合是安全的。
            if (threadIdRef.current === tid) {
              setChat((s) => applyChatEvent(s, event as Event))
            }
          },
          onRunFailed: ({ error }) => {
            if (threadIdRef.current === tid) {
              setChat((s) => ({ ...s, running: false, error: error.message }))
            }
          },
        },
      )
    } catch (err) {
      if (threadIdRef.current === tid) {
        setChat((s) => ({
          ...s,
          running: false,
          error: err instanceof Error ? err.message : 'run failed',
        }))
      }
    } finally {
      if (runIdRef.current === runId) {
        runIdRef.current = null
        agentRef.current = null
      }
      if (nodeId !== null) {
        // runId 的 A 行锚定由服务端在运行启动时完成；此处仅刷新树投影，
        // 回答行与主线视图随之就位。
        void refreshDialogueTree(tid)
      }
      void refreshPending(tid)
      void reloadSessions()
    }
  }

  // handleForkSwitch 在分叉点左右切换主线选择：只改 selected 并以主线
  // 过滤快照重投影视图，不重跑模型。运行中禁用（树状态以服务端为准）。
  const handleForkSwitch = async (nodeId: string, direction: 'left' | 'right') => {
    const tid = threadId
    setForkBusy(true)
    try {
      const tree = await switchDialogueMainline(tid, nodeId, direction)
      if (threadIdRef.current !== tid) {
        return
      }
      setDialogue(tree)
      const items = await fetchDialogueHistory(tid)
      if (threadIdRef.current !== tid || runIdRef.current !== null) {
        return
      }
      setChat((s) => ({ ...s, items }))
    } catch (err) {
      setChat((s) => ({
        ...s,
        error: err instanceof Error ? err.message : '分支切换失败',
      }))
    } finally {
      setForkBusy(false)
    }
  }

  // handleEditQuestion 打开该条提问的行内编辑态（原气泡替换为编辑器，
  // 原文预填）：记录对应主线提问节点与消息下标，发送时经 submit 编辑
  // 路径建兄弟提问（同分叉组、接管主线选择）。同一时刻至多一条编辑态。
  // 消息序对主线提问序的对位按 isQuestionMessage 口径：任务结果回送不是
  // 提问，不计入，否则后续提问的节点与剪枝下标都会后移。
  const handleEditQuestion = (messageId: string, content: string) => {
    const tree = dialogueRef.current
    if (tree === null) {
      return
    }
    const questions = mainlineQuestions(tree)
    const userMessages = chat.items.filter(
      (item): item is MessageItem => item.kind === 'message' && isQuestionMessage(item),
    )
    const index = userMessages.findIndex((item) => item.id === messageId)
    if (index < 0 || index >= questions.length) {
      return
    }
    const messageIndex = chat.items.findIndex(
      (item) => item.kind === 'message' && isQuestionMessage(item) && item.id === messageId,
    )
    setInlineEdit({ messageId, messageIndex, nodeId: questions[index].nodeId, text: content })
  }

  // submitInlineEdit 提交行内编辑：写入重编辑目标与剪枝下标后按编辑
  // 文本走正常发送路径（先建兄弟提问，再以 dialogue.nodeId 发起运行）。
  const submitInlineEdit = () => {
    if (inlineEdit === null) {
      return
    }
    editOfRef.current = inlineEdit.nodeId
    editIndexRef.current = inlineEdit.messageIndex
    setInlineEdit(null)
    void send(inlineEdit.text)
  }

  const cancelInlineEdit = () => {
    setInlineEdit(null)
  }

  // mainlineQuestionFor 按用户消息 id 定位其主线提问与分叉位次（消息序
  // 与主线提问序一一对应，对位口径为 isQuestionMessage——任务结果回送
  // 不是提问，不计入消息序）：工具位与提问导航共用同一映射。存量无树会
  // 话或消息不在主线提问序内返回 undefined。
  const mainlineQuestionFor = (
    messageId: string,
  ): { question: DialogueNodeDTO; fork: { index: number; count: number } | undefined } | undefined => {
    const tree = dialogue
    if (tree === null || tree.nodes.length === 0) {
      return undefined
    }
    const questions = mainlineQuestions(tree)
    const userMessages = chat.items.filter(
      (chatItem): chatItem is MessageItem => chatItem.kind === 'message' && isQuestionMessage(chatItem),
    )
    const index = userMessages.findIndex((chatItem) => chatItem.id === messageId)
    if (index < 0 || index >= questions.length) {
      return undefined
    }
    const question = questions[index]
    const group = forkGroupOf(tree, question.parentId)
    const position = group.findIndex((node) => node.nodeId === question.nodeId)
    const fork = group.length > 1 && position >= 0 ? { index: position, count: group.length } : undefined
    return { question, fork }
  }

  // forkOf 供提问导航弹框行展示分叉位次（i/n）。
  const forkOf = (messageId: string) => mainlineQuestionFor(messageId)?.fork

  // renderUserTools 为用户消息注入树化工具：分叉点切换控件（组内多于
  // 一个兄弟时）与重编辑按钮。存量会话不注入（工具位只有复制提问）。
  const renderUserTools = (item: MessageItem) => {
    const tree = dialogue
    if (tree === null || tree.nodes.length === 0 || chat.running) {
      return undefined
    }
    const located = mainlineQuestionFor(item.id)
    if (located === undefined) {
      return undefined
    }
    const { question, fork } = located
    return (
      <>
        {fork !== undefined && (
          <ForkNavigator
            index={fork.index}
            count={fork.count}
            disabled={forkBusy}
            onPrev={() => void handleForkSwitch(question.nodeId, 'left')}
            onNext={() => void handleForkSwitch(question.nodeId, 'right')}
          />
        )}
        <button
          type="button"
          onClick={() => handleEditQuestion(item.id, item.content)}
          aria-label="重编辑提问"
          className="inline-flex cursor-pointer items-center gap-1 rounded-md px-1.5 py-0.5 text-xs text-muted-foreground transition-colors hover:bg-soft hover:text-foreground"
        >
          <PenLineIcon aria-hidden className="size-3.5" />
          重编辑
        </button>
      </>
    )
  }

  const handleCancel = async () => {
    const runId = runIdRef.current
    if (runId === null) {
      return
    }
    try {
      // cancelled：服务端经原流下发终止事件，reducer 收敛 running；
      // not-running：运行已结束的正常竞态，无需处理。
      await cancelRun(threadId, runId)
    } catch (err) {
      setChat((s) => ({
        ...s,
        error: err instanceof Error ? err.message : 'cancel failed',
      }))
    }
  }

  // jumpToQuestion 按用户消息 id 定位并平滑滚到该提问上沿：滚动由
  // scrollIntoView 在滚动区内完成，滚动事件随后把贴底跟随判定为 false，
  // 后续流式增量不会把读者拉回底部；系统开启减弱动效时退化为即时定位。
  const jumpToQuestion = (messageId: string) => {
    const container = scrollRef.current
    if (container === null) {
      return
    }
    const target = container.querySelector<HTMLElement>(`[data-message-id="${messageId}"]`)
    if (target === null) {
      return
    }
    const reduceMotion =
      typeof window.matchMedia === 'function' &&
      window.matchMedia('(prefers-reduced-motion: reduce)').matches
    target.scrollIntoView({ block: 'start', behavior: reduceMotion ? 'auto' : 'smooth' })
  }

  const handleNewThread = () => {
    setThreadId(newId('thread'))
  }

  const handleLogout = async () => {
    // 后端撤销失败也要清本地态（见 api/session.ts logout），随后回登录页。
    await logout()
    navigate('/login', { replace: true })
  }

  // threadList 是侧栏会话清单：对话树线程与框架会话按 id 合并去重，
  // 同 id 取较新的时间元数据，名称任一来源非空即保留（改名结果不会因
  // 另一来源缺字段而丢失），整体按活动时间降序。
  const threadList = useMemo(() => {
    const byId = new Map<string, AgentSessionMeta | DialogueThreadMeta>()
    const merge = (entry: AgentSessionMeta | DialogueThreadMeta) => {
      const existing = byId.get(entry.id)
      if (existing === undefined) {
        byId.set(entry.id, entry)
        return
      }
      const newer = new Date(entry.updatedAt).getTime() >= new Date(existing.updatedAt).getTime() ? entry : existing
      const name = (entry.name ?? '').trim() || (existing.name ?? '').trim()
      byId.set(entry.id, name === '' ? newer : { ...newer, name })
    }
    for (const thread of dialogueThreads) {
      merge(thread)
    }
    for (const session of sessions) {
      merge(session)
    }
    return [...byId.values()].sort(
      (a, b) => new Date(b.updatedAt).getTime() - new Date(a.updatedAt).getTime(),
    )
  }, [dialogueThreads, sessions])

  return (
    <div className="flex h-full overflow-hidden bg-background">
      {/* 窄屏（<md）遮罩抽屉：侧栏 fixed 覆盖 + 点击遮罩收起；md 起维持
       * 常驻 flex 子元素布局。 */}
      {mobileSidebar && (
        <div aria-hidden className="fixed inset-0 z-30 bg-overlay md:hidden" onClick={() => setMobileSidebar(false)} />
      )}
      <aside
        aria-label="会话侧栏"
        className={`flex w-72 shrink-0 flex-col border-r border-sidebar-border bg-sidebar max-md:fixed max-md:inset-y-0 max-md:left-0 max-md:z-40 max-md:shadow-lg ${
          mobileSidebar ? 'max-md:flex' : 'max-md:hidden'
        }`}
      >
        <div className="flex items-center gap-2.5 px-5 pt-5 pb-4">
          <GrapeMark className="h-9 w-9" />
          <div className="min-w-0 flex-1">
            <h2 className="text-sm font-semibold text-foreground">Grape</h2>
            <p className="truncate text-xs text-muted-foreground">AI 对话工作台</p>
          </div>
        </div>
        <div className="px-4 pb-3">
          <Button type="button" onClick={handleNewThread} className="w-full">
            <PlusIcon aria-hidden className="size-4" />
            新建会话
          </Button>
        </div>
        {sessionsError !== null && (
          <Alert variant="destructive" className="mx-4 mb-3">
            <CircleAlertIcon aria-hidden className="mt-0.5 shrink-0" />
            <AlertDescription>
              <span>会话列表加载失败：{sessionsError}</span>
            </AlertDescription>
          </Alert>
        )}
        {/* 滚动条常显（thin 轨道）以固定占位：内容从不满到溢出时不再因
            滚动条出现/消失而挤动消息宽度。 */}
        <nav className="min-h-0 flex-1 overflow-y-scroll px-3 pb-4">
          <ul aria-label="会话列表" className="space-y-1">
            {threadList.length === 0 && (
              <li className="px-3 py-8 text-center text-xs text-muted-foreground">
                暂无会话，发送第一条消息即开始
              </li>
            )}
            {threadList.map((session) => {
              const active = session.id === threadId
              const named = (session.name ?? '').trim() !== ''
              const title = sessionTitle(session)
              return (
                <li key={session.id} className="group relative">
                  <button
                    type="button"
                    aria-current={active ? 'true' : undefined}
                    onClick={() => setThreadId(session.id)}
                    className={`flex w-full cursor-pointer flex-col items-start gap-0.5 rounded-xl px-3 py-2.5 text-left transition-colors select-none hover:bg-sidebar-accent focus-visible:outline-2 focus-visible:outline-offset-2 focus-visible:outline-sidebar-ring ${
                      active ? 'bg-brand-soft hover:bg-brand-soft' : ''
                    } ${named ? 'pr-10' : ''}`}
                  >
                    <span
                      title={title}
                      className={`w-full truncate text-sm font-medium ${
                        active ? 'text-brand-text' : 'text-foreground'
                      }`}
                    >
                      {title}
                    </span>
                    <time
                      dateTime={session.updatedAt}
                      className={`text-xs ${active ? 'text-brand-text' : 'text-muted-foreground'}`}
                    >
                      {formatTime(session.updatedAt)}
                    </time>
                  </button>
                  {/* 尚无名称行的存量会话服务端返回 404，只在已命名会话上
                      提供入口。 */}
                  {named && (
                    <DropdownMenu>
                      <DropdownMenuTrigger asChild>
                        <Button
                          type="button"
                          variant="ghost"
                          size="icon-sm"
                          aria-label={`重命名会话 ${sessionTitle(session)}`}
                          className="hover-reveal pointer-events-none absolute top-1.5 right-1.5 opacity-0 transition-opacity group-hover:pointer-events-auto group-hover:opacity-100 focus-visible:pointer-events-auto focus-visible:opacity-100"
                        >
                          <PenLineIcon aria-hidden className="size-3.5" />
                        </Button>
                      </DropdownMenuTrigger>
                      <DropdownMenuContent align="end" className="w-36">
                        <DropdownMenuItem onSelect={() => openRename(session)}>重命名</DropdownMenuItem>
                      </DropdownMenuContent>
                    </DropdownMenu>
                  )}
                </li>
              )
            })}
          </ul>
        </nav>
        {/* 系统设置固定侧栏底部，与设置页「返回工作台」同位置同款式；
            运维复现/登出收进同行的更多菜单，系统设置链接本身仍直达设置页。 */}
        <div className="shrink-0 border-t border-sidebar-border p-3">
          <div className="flex items-center gap-1">
            <Link
              to="/settings"
              className="flex min-w-0 flex-1 items-center gap-2 rounded-xl px-3 py-2 text-sm font-medium text-foreground transition-colors select-none hover:bg-sidebar-accent focus-visible:outline-2 focus-visible:outline-offset-2 focus-visible:outline-sidebar-ring"
            >
              <SettingsIcon aria-hidden className="size-4 shrink-0" />
              系统设置
            </Link>
            <DropdownMenu>
              <DropdownMenuTrigger asChild>
                <Button type="button" variant="ghost" size="icon-sm" aria-label="更多操作">
                  <MoreHorizontalIcon aria-hidden className="size-4" />
                </Button>
              </DropdownMenuTrigger>
              <DropdownMenuContent side="top" align="end" className="w-40">
                <DropdownMenuItem onSelect={() => navigate('/replay')}>
                  <FlaskConicalIcon aria-hidden className="size-4" />
                  运维复现
                </DropdownMenuItem>
                <DropdownMenuSeparator />
                <DropdownMenuItem variant="destructive" onSelect={() => setLogoutOpen(true)}>
                  <LogOutIcon aria-hidden className="size-4" />
                  登出
                </DropdownMenuItem>
              </DropdownMenuContent>
            </DropdownMenu>
          </div>
          {/* 登出二次确认：撤销会话不可撤回，误触菜单项的代价高。 */}
          <AlertDialog open={logoutOpen} onOpenChange={setLogoutOpen}>
            <AlertDialogContent size="sm">
              <AlertDialogHeader>
                <AlertDialogTitle>确认登出？</AlertDialogTitle>
                <AlertDialogDescription>
                  登出将撤销当前会话并返回登录页，未发送的输入将丢失。
                </AlertDialogDescription>
              </AlertDialogHeader>
              <AlertDialogFooter>
                <AlertDialogCancel>取消</AlertDialogCancel>
                <AlertDialogAction onClick={handleLogout}>登出</AlertDialogAction>
              </AlertDialogFooter>
            </AlertDialogContent>
          </AlertDialog>
          {/* 会话改名：只改展示名称，不影响提问正文与对话树结构。 */}
          <Dialog
            open={renameTarget !== null}
            onOpenChange={(open) => {
              if (!open && !renameBusy) {
                setRenameTarget(null)
              }
            }}
          >
            <DialogContent size="sm">
              <DialogHeader>
                <DialogTitle>重命名会话</DialogTitle>
                <DialogDescription>名称最长 128 个字符，留空不可保存。</DialogDescription>
              </DialogHeader>
              <Input
                aria-label="会话名称"
                value={renameValue}
                maxLength={128}
                autoFocus
                onChange={(event) => setRenameValue(event.target.value)}
                aria-invalid={renameError !== null}
                aria-describedby={renameError !== null ? 'thread-rename-error' : undefined}
                onKeyDown={(event) => {
                  // IME 组合中的 Enter 是候选确认，不触发提交。
                  if (event.nativeEvent.isComposing || event.keyCode === 229) {
                    return
                  }
                  if (event.key === 'Enter') {
                    event.preventDefault()
                    void submitRename()
                  }
                }}
              />
              {renameError !== null && (
                <p id="thread-rename-error" role="alert" className="text-sm text-destructive">
                  {renameError}
                </p>
              )}
              <DialogFooter>
                <Button type="button" variant="outline" disabled={renameBusy} onClick={() => setRenameTarget(null)}>
                  取消
                </Button>
                <Button type="button" disabled={renameBusy} onClick={() => void submitRename()}>
                  保存
                </Button>
              </DialogFooter>
            </DialogContent>
          </Dialog>
        </div>
      </aside>

      <main aria-label="对话区" className="flex min-w-0 flex-1 flex-col">
        <header className="flex h-14 shrink-0 items-center justify-between gap-4 border-b bg-card px-6">
          <div className="flex min-w-0 items-center gap-1.5">
            <Button
              type="button"
              variant="ghost"
              size="icon-sm"
              aria-label="切换会话侧栏"
              aria-expanded={mobileSidebar}
              className="md:hidden"
              onClick={() => setMobileSidebar((v) => !v)}
            >
              <MenuIcon aria-hidden className="size-4" />
            </Button>
            <h1 className="truncate text-base font-semibold text-foreground">Grape AI 对话</h1>
          </div>
          <div className="flex shrink-0 items-center gap-1.5">
            <span className="hidden text-sm text-muted-foreground lg:inline">
              欢迎，{user?.nickname || user?.name || '用户'}
            </span>
            <Separator orientation="vertical" className="hidden h-4 lg:block" />
            <AccentPicker />
            <ModeToggle />
          </div>
        </header>

        {(historyError !== null || chat.error !== null) && (
          <div className="mx-auto w-full max-w-5xl 2xl:max-w-6xl space-y-2 px-6 pt-4">
            {historyError !== null && (
              <Alert variant="destructive">
                <CircleAlertIcon aria-hidden className="mt-0.5 shrink-0" />
                <AlertDescription>
                  <span>历史加载失败：{historyError}</span>
                </AlertDescription>
              </Alert>
            )}
            {chat.error !== null && (
              <Alert variant="destructive">
                <CircleAlertIcon aria-hidden className="mt-0.5 shrink-0" />
                <AlertDescription>
                  <span>运行出错：{chat.error}</span>
                </AlertDescription>
              </Alert>
            )}
          </div>
        )}

        {chat.steps.length > 0 && (
          <ol aria-label="运行步骤" className="mx-auto flex w-full max-w-5xl 2xl:max-w-6xl flex-wrap items-center gap-2 px-6 pt-4">
            {chat.steps.map((step, index) => (
              <li key={`${step.name}-${index}`}>
                <Badge variant="outline" className="gap-1.5 shadow-xs">
                  <span
                    aria-hidden
                    className={`size-1.5 rounded-full ${
                      step.finished ? 'bg-success-text' : 'animate-pulse bg-primary'
                    }`}
                  />
                  {step.name}
                  {step.finished ? '' : '…'}
                </Badge>
              </li>
            ))}
          </ol>
        )}

        {/* 滚动区与提问导航同处一个定位容器：导航固定在右侧中部，不随
            消息滚动。overflow-y-scroll + 全局 thin 滚动条：轨道常驻，避免
            内容越过视口高度时滚动条出现挤动消息宽度。onScroll 只更新
            「是否停在底部」，供贴底跟随判定。 */}
        <div className="relative flex min-h-0 flex-1 flex-col">
          <div
            ref={scrollRef}
            data-testid="chat-scroll"
            onScroll={(event) => {
              const el = event.currentTarget
              stickToBottomRef.current =
                el.scrollHeight - el.scrollTop - el.clientHeight <= SCROLL_BOTTOM_THRESHOLD_PX
            }}
            className="min-h-0 flex-1 overflow-y-scroll"
          >
            <div className="mx-auto w-full max-w-5xl 2xl:max-w-6xl space-y-4 px-6 py-6">
              {/* 待确认时运行挂起等人决定，不呈现「正在思考」：载入提示只
                  表示模型侧仍在处理。 */}
              <MessageList
                items={chat.items}
                running={chat.running && chat.confirmations.length === 0}
                renderUserTools={renderUserTools}
                editBubble={
                  inlineEdit !== null
                    ? {
                        messageId: inlineEdit.messageId,
                        editor: (
                          <QuestionEditor
                            value={inlineEdit.text}
                            busy={chat.running}
                            onChange={(text) => {
                              setInlineEdit((s) => (s === null ? s : { ...s, text }))
                            }}
                            onSubmit={submitInlineEdit}
                            onCancel={cancelInlineEdit}
                          />
                        ),
                      }
                    : undefined
                }
              />
              {chat.confirmations.length > 0 && (
                <p role="status" className="sr-only">
                  有 {chat.confirmations.length} 个工具请求等待确认
                </p>
              )}
              {chat.confirmations.map((confirmation) => (
                <ConfirmationCard
                  key={confirmation.confirmationId}
                  confirmation={confirmation}
                  threadId={threadId}
                  onDecided={(id) => {
                    setChat((s) => ({
                      ...s,
                      confirmations: s.confirmations.filter((c) => c.confirmationId !== id),
                    }))
                    void refreshPending(threadId)
                    // 决定成功与 404 已失效共用此回调：卡片移除后重拉历史
                    // 快照，收敛续跑产物（另一端决定同路径生效）。
                    convergeHistoryAfterDecision(threadId)
                  }}
                  onFailed={(_id, message) => {
                    setChat((s) => ({ ...s, error: `确认提交失败：${message}` }))
                  }}
                />
              ))}
            </div>
          </div>
          <QuestionNavigator
            items={chat.items}
            onJump={jumpToQuestion}
            forkOf={forkOf}
            forkBusy={forkBusy || chat.running}
            onForkSwitch={(messageId, direction) => {
              const located = mainlineQuestionFor(messageId)
              if (located !== undefined) {
                void handleForkSwitch(located.question.nodeId, direction)
              }
            }}
          />
        </div>

        <form
          onSubmit={(e) => {
            e.preventDefault()
            void send()
          }}
          className="shrink-0 border-t bg-card px-6 pt-4 pb-3"
        >
          <div className="mx-auto w-full max-w-5xl 2xl:max-w-6xl">
            <div className="flex items-end rounded-2xl border border-input bg-card p-2 shadow-xs transition focus-within:border-ring focus-within:ring-2 focus-within:ring-ring">
              {/* 会话工具：工具箱启停（用户默认写后端、本会话覆盖存浏览器
                  本地经 forwardedProps 随运行下发）；对在途运行不即时生效，
                  运行中同样禁用。 */}
              <ToolboxPanel threadId={threadId} disabled={chat.running} />
              {/* 思考强度：触发器只显示图标与档位，点击弹出档位单选；在途
                  运行保持启动时的取值，运行时禁用避免误解为即时生效。 */}
              <ThinkingPicker
                value={thinkingLevel}
                onChange={changeThinkingLevel}
                disabled={chat.running}
              />
              <Textarea
                ref={inputRef}
                aria-label="输入消息"
                rows={1}
                className="max-h-40 min-h-9 flex-1 resize-none border-0 bg-transparent px-2 py-1.5 text-sm leading-relaxed shadow-none focus-visible:border-0 focus-visible:ring-0"
                value={input}
                onChange={(e) => setInput(e.target.value)}
                placeholder="输入消息"
                onKeyDown={(e) => {
                  // IME 组合中的 Enter 是候选确认，不作为发送。
                  if (e.nativeEvent.isComposing || e.keyCode === 229) {
                    return
                  }
                  if (e.key === 'Enter' && !e.shiftKey) {
                    e.preventDefault()
                    void send()
                  }
                }}
              />
              {chat.running ? (
                <Button
                  type="button"
                  variant="outline"
                  onClick={() => void handleCancel()}
                  className="text-destructive hover:bg-destructive-soft hover:text-destructive"
                >
                  <SquareIcon aria-hidden className="size-4" />
                  取消
                </Button>
              ) : (
                <Button type="submit" disabled={input.trim() === ''}>
                  <SendIcon aria-hidden className="size-4" />
                  发送
                </Button>
              )}
            </div>
            <p className="px-1 pt-1.5 text-center text-xs text-muted-foreground">Enter 发送 · Shift+Enter 换行</p>
          </div>
        </form>
      </main>
    </div>
  )
}
