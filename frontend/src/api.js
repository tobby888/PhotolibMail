export const formatDate = new Intl.DateTimeFormat('zh-CN', {
  timeZone: 'Asia/Shanghai',
  dateStyle: 'medium',
  timeStyle: 'medium',
})

export function date(value) {
  return value ? formatDate.format(new Date(value)) : '—'
}

// Scheduled sending uses Beijing time (UTC+8, no DST) regardless of the
// browser's time zone, matching how every date in the console is displayed.
const BEIJING_OFFSET_MS = 8 * 3600 * 1000

// Date -> "YYYY-MM-DDTHH:mm" for <input type="datetime-local">, in Beijing time.
export function toBeijingInput(d) {
  return new Date(d.getTime() + BEIJING_OFFSET_MS).toISOString().slice(0, 16)
}

// "YYYY-MM-DDTHH:mm" (Beijing time) -> Date, or null when empty/invalid.
export function fromBeijingInput(value) {
  if (!value) return null
  const d = new Date(`${value}:00+08:00`)
  return Number.isNaN(d.getTime()) ? null : d
}

export const messageStatusLabels = {
  PENDING: '排队中',
  SENDING: '发送中',
  SENT: '已送达',
  FAILED: '失败',
  CANCELED: '已取消',
}

export function messageStatusClass(status) {
  return { SENT: 'ok', FAILED: 'err', CANCELED: 'warn' }[status] || 'info'
}

// A PENDING mail whose scheduled time is still ahead is waiting for its slot.
export function isAwaitingSchedule(m) {
  return m.status === 'PENDING' && m.scheduledAt && new Date(m.scheduledAt).getTime() > Date.now()
}

export async function api(path, options = {}) {
  const headers = { ...(options.headers || {}) }
  if (options.body && typeof options.body === 'object' && !(options.body instanceof FormData)) {
    headers['Content-Type'] = 'application/json'
    options = { ...options, body: JSON.stringify(options.body) }
  }
  const response = await fetch(path, { ...options, headers })
  if (response.status === 204) return null
  let payload = null
  try {
    payload = await response.json()
  } catch {
    payload = null
  }
  if (!response.ok || (payload && payload.code && payload.code !== 'OK')) {
    const error = new Error(payload?.message || `请求失败（HTTP ${response.status}）`)
    error.status = response.status
    error.code = payload?.code
    throw error
  }
  return payload && 'data' in payload ? payload.data : payload
}
