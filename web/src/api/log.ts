import request from './request'
import type { RawLogDownloadTicket } from '@/utils/rawLogDownload'

export const logApi = {
  list(params?: {
    task_id?: number
    status?: number
    keyword?: string
    page?: number
    page_size?: number
    /**
     * 执行时间范围，RFC3339 串。用 utils/datetime.ts 的 toDateRangeParams 生成——
     * 它会把 el-date-picker 给回来的两个 00:00:00 的 Date 收拢成
     * 「起始日 00:00:00.000 ~ 结束日 23:59:59.999」，避免结束日当天整天被漏掉。
     * 服务端按 created_at 闭区间过滤（见 server/handler/log.go 的 List）。
     */
    start_time?: string
    end_time?: string
    /** 传 0 时列表不返回 content（一页日志的正文可能有几 MB）；不传照旧返回。看正文用 detail */
    with_content?: 0
  }) {
    return request.get('/logs', { params }) as Promise<{ data: any[]; total: number; page: number; page_size: number }>
  },

  detail(id: number) {
    return request.get(`/logs/${id}`) as Promise<any>
  },

  // 换取「下载原始日志」的短期票据。真正的文件由浏览器原生下载去拉，不走 axios。
  rawDownloadTicket(id: number) {
    return request.get(`/logs/${id}/raw-ticket`) as Promise<RawLogDownloadTicket>
  },

  // 勾选批量下载（issue #196）：同样先换票据，再由浏览器原生下载。
  // zip = 每条一个 .log；text = 按开始时间合并成一个 .txt（每条前一行标题，方便整份发给 AI）。
  batchArchiveTicket(ids: number[], format: 'zip' | 'text' = 'zip') {
    return request.get('/logs/archive-ticket', {
      params: { ids: ids.join(','), format }
    }) as Promise<RawLogDownloadTicket & { file_count: number }>
  },

  delete(id: number) {
    return request.delete(`/logs/${id}`) as Promise<{ message: string }>
  },

  batchDelete(ids: number[]) {
    return request.post('/logs/batch-delete', { ids }) as Promise<{ message: string }>
  },

  clean(days?: number) {
    return request.delete('/logs/clean', { params: { days } }) as Promise<{ message: string }>
  }
}
