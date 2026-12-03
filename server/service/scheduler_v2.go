package service

import (
	"fmt"
	"log"
	"sync"
	"sync/atomic"
	"time"

	"daidai-panel/database"
	"daidai-panel/model"
	panelcron "daidai-panel/pkg/cron"

	"github.com/robfig/cron/v3"
)

type SchedulerConfig struct {
	WorkerCount  int
	QueueSize    int
	RateInterval time.Duration
}

// ExecutionRequest.TriggerType 的取值，供调度器生产端与执行器闸门共用，避免字面量拼写漂移。
const (
	TriggerTypeCron    = "cron"
	TriggerTypeManual  = "manual"
	TriggerTypeStartup = "startup"
)

type ExecutionRequest struct {
	TaskID      uint
	Task        *model.Task
	TriggerType string
	RetryIndex  int
	LogID       string
	TaskLogID   uint
	CommandPlan *CommandExecutionPlan
	// DelayResolved 标记本次请求已经完成过随机延迟判定。
	// 延迟等待通过“重新入队”实现，这个标记用于防止重新入队后再次延迟。
	DelayResolved bool

	// taskLog / tinyLog 由 OnTaskExecuting 准备、交给 RunTask 使用，只在包内流转。
	taskLog *model.TaskLog
	tinyLog *TinyLog

	// queueSeq 是首次 Enqueue 时分配的入队序号（从 1 起单调递增，0 表示还没入过队）。
	// 随机延迟重新入队时沿用原号，CancelQueued 靠它判断「这条请求是不是在取消之前排上的」。
	queueSeq uint64
}

type ExecutionResult struct {
	Success  bool
	ExitCode int
	Duration float64
	Output   string
	Error    error
}

type SchedulerEventHandler interface {
	OnTaskScheduled(req *ExecutionRequest)
	// ResolveExecutionDelay 返回本次执行在占用并发槽位之前需要等待的时长（0 表示无需等待）。
	ResolveExecutionDelay(req *ExecutionRequest) time.Duration
	// OnTaskExecuting 只做执行前准备（依赖检查、解析命令、建立日志记录），不得阻塞到任务结束。
	OnTaskExecuting(req *ExecutionRequest) error
	OnTaskStarted(req *ExecutionRequest)
	// RunTask 同步执行任务直到结束（含全部重试），worker 以此实现真正的并发上限。
	RunTask(req *ExecutionRequest)
	OnTaskCompleted(req *ExecutionRequest, result *ExecutionResult)
	OnTaskFailed(req *ExecutionRequest, err error)
}

// workerResizeSignalBuffer 是「并发数被调小」唤醒信号的缓冲长度。
// 信号只是让空闲 worker 回到循环顶部重新判断一次，多发少发都不影响正确性，
// 缓冲满了直接丢弃即可，绝不能阻塞调用方。
const workerResizeSignalBuffer = 128

type SchedulerV2 struct {
	config       SchedulerConfig
	cron         *cron.Cron
	entryMap     map[uint][]cron.EntryID
	stopEntryMap map[uint][]cron.EntryID
	entryLock    sync.RWMutex
	taskQueue    chan *ExecutionRequest
	rateLimiter  <-chan time.Time
	stopCh       chan struct{}
	wg           sync.WaitGroup
	handler      SchedulerEventHandler
	runningTasks map[uint][]int64
	runningLock  sync.RWMutex
	stopOnce     sync.Once
	stopped      atomic.Bool

	// worker 数量可以在运行期调整，用于让「定时任务最大并发数」保存后立刻生效。
	// desiredWorkers / liveWorkers 用普通 int 加一把小锁保护，刻意不用 atomic：
	// 「超编就退休」是典型的 check-then-act，用 atomic 会让两个超编 worker 同时
	// 判定自己该退出，最终退得比该退的多。这里的操作频率极低，锁开销可以忽略。
	workerLock         sync.Mutex
	desiredWorkers     int
	liveWorkers        int
	workerSeq          int
	workersInitialized bool
	// resizeCh 负责把「并发数被调小」的消息推给空闲 worker——
	// 它们本来一直阻塞在 taskQueue 上，不叫醒就发现不了自己已经超编。
	resizeCh chan struct{}

	// 取消排队（issue #191）：不去 channel 里翻找、摘除请求，而是给每条请求一个入队序号，
	// 取消时记下该任务此刻的序号截止线，序号不超过截止线的请求在 worker 取到 / 延迟到期时一律丢弃。
	// enqueueSeq 是全局递增的序号发号器；cancelCutoff 记 taskID -> 截止线，只增不减。
	// 条目数最多等于被停止过的任务数，不需要清理；任务 id 被复用时，新任务的请求序号一定更大，不会被误伤。
	enqueueSeq   atomic.Uint64
	cancelLock   sync.Mutex
	cancelCutoff map[uint]uint64
}

func NewSchedulerV2(config SchedulerConfig, handler SchedulerEventHandler) *SchedulerV2 {
	if config.WorkerCount <= 0 {
		config.WorkerCount = 4
	}
	if config.QueueSize <= 0 {
		config.QueueSize = 100
	}
	if config.RateInterval <= 0 {
		config.RateInterval = 200 * time.Millisecond
	}

	s := &SchedulerV2{
		config:       config,
		cron:         cron.New(cron.WithSeconds(), cron.WithChain(cron.Recover(cron.DefaultLogger))),
		entryMap:     make(map[uint][]cron.EntryID),
		stopEntryMap: make(map[uint][]cron.EntryID),
		taskQueue:    make(chan *ExecutionRequest, config.QueueSize),
		rateLimiter:  time.Tick(config.RateInterval),
		stopCh:       make(chan struct{}),
		handler:      handler,
		runningTasks: make(map[uint][]int64),
		resizeCh:     make(chan struct{}, workerResizeSignalBuffer),
		cancelCutoff: make(map[uint]uint64),
	}

	return s
}

func (s *SchedulerV2) Start() {
	s.workerLock.Lock()
	// 只在从未设置过时才用构造参数播种，这样「Start 之前就调过 SetWorkerCount」不会被覆盖。
	if !s.workersInitialized {
		s.workersInitialized = true
		s.desiredWorkers = s.config.WorkerCount
	}
	desired := s.desiredWorkers
	s.spawnWorkersLocked()
	s.workerLock.Unlock()

	s.cron.Start()
	log.Printf("scheduler v2 started: %d workers, queue size %d", desired, s.config.QueueSize)
}

// SetWorkerCount 在运行期调整并发上限（即 worker 数量），返回调整前后的目标值。
// 调大立刻补齐 worker；调小只是把多余的 worker 标记为超编，它们会在两次任务之间自行退出，
// 绝不会打断正在执行的任务。n < 1 会被钳到 1。
func (s *SchedulerV2) SetWorkerCount(n int) (previous int, applied int) {
	if s == nil {
		return 0, 0
	}
	if n < 1 {
		n = 1
	}

	s.workerLock.Lock()
	previous = s.desiredWorkers
	s.workersInitialized = true
	s.desiredWorkers = n
	s.spawnWorkersLocked()
	surplus := s.liveWorkers - s.desiredWorkers
	s.workerLock.Unlock()

	// 空闲 worker 阻塞在 taskQueue 上，不叫醒它们就得等到下一个任务进来才会发现自己该退休；
	// 队列长期空闲时，调小并发数会一直不生效。非阻塞发送：channel 满了也无所谓，
	// worker 回到循环顶部本来就会重新判断一次。
	for i := 0; i < surplus; i++ {
		select {
		case s.resizeCh <- struct{}{}:
		default:
		}
	}

	return previous, n
}

// GetWorkerCount 返回当前存活的 worker 数量，也就是真实生效的并发上限。
// 调小并发数之后，它会随着多余 worker 陆续收工逐步降到目标值。
func (s *SchedulerV2) GetWorkerCount() int {
	if s == nil {
		return 0
	}

	s.workerLock.Lock()
	defer s.workerLock.Unlock()
	return s.liveWorkers
}

// spawnWorkersLocked 把存活 worker 补到 desiredWorkers，必须在持有 workerLock 时调用。
func (s *SchedulerV2) spawnWorkersLocked() {
	if s.stopped.Load() {
		// 已经在关停流程里就不要再补 worker，否则可能和 WaitWorkers 里的 wg.Wait 撞车。
		return
	}

	for s.liveWorkers < s.desiredWorkers {
		s.liveWorkers++
		id := s.workerSeq
		s.workerSeq++
		s.wg.Add(1)
		go s.worker(id)
	}
}

// retireWorkerIfSurplus 在同一把锁内完成「判断自己是否超编 + 注销自己」。
// 这两步必须原子：先判断后减计数的话，多个超编 worker 会同时判定该退出，退得比该退的多。
func (s *SchedulerV2) retireWorkerIfSurplus() bool {
	s.workerLock.Lock()
	defer s.workerLock.Unlock()

	if s.liveWorkers <= s.desiredWorkers {
		return false
	}
	s.liveWorkers--
	return true
}

// releaseWorkerSlot 用于「退休」之外的退出路径（调度器关停、goroutine 异常退出）。
func (s *SchedulerV2) releaseWorkerSlot() {
	s.workerLock.Lock()
	defer s.workerLock.Unlock()

	if s.liveWorkers > 0 {
		s.liveWorkers--
	}
}

// Stop 保留为“不再接新活 + 等待 worker 收工”的组合，方便一次性关停。
// 关机流程需要在两步之间插入“中断执行中的进程”，请改用 SignalStop + WaitWorkers。
func (s *SchedulerV2) Stop() {
	if s == nil {
		return
	}

	s.SignalStop()
	if !s.WaitWorkers(5 * time.Second) {
		log.Println("scheduler v2 stop timed out; continuing shutdown")
	}
	log.Println("scheduler v2 stopped")
}

// schedulerCronCallbackWait 是 SignalStop 等「正在跑的 cron 回调」的上限。
// 回调只做两件事：定时触发入队（stopped 已经置位，入队本来就会被拒）与定时停止，不值得无限等。
// 回调要读写数据库：唯一的连接被恢复备份这类长事务占着时它会一直卡住，而关停的下一步（杀任务）排在它后面。
const schedulerCronCallbackWait = time.Second

// SignalStop 停掉 cron、关闭 stopCh 并拒绝新的入队，但不等待正在执行的任务。
func (s *SchedulerV2) SignalStop() {
	if s == nil {
		return
	}

	s.stopOnce.Do(func() {
		s.stopped.Store(true)

		if s.cron != nil {
			select {
			case <-s.cron.Stop().Done():
			case <-time.After(schedulerCronCallbackWait):
				log.Printf("scheduler v2: cron callbacks still running after %s, not waiting for them", schedulerCronCallbackWait)
			}
		}

		if s.stopCh != nil {
			close(s.stopCh)
		}
	})
}

// WaitWorkers 等待所有 worker 退出，返回是否在超时前完成。timeout <= 0 表示一直等。
func (s *SchedulerV2) WaitWorkers(timeout time.Duration) bool {
	if s == nil {
		return true
	}

	done := make(chan struct{})
	go func() {
		s.wg.Wait()
		close(done)
	}()

	if timeout <= 0 {
		<-done
		return true
	}

	select {
	case <-done:
		return true
	case <-time.After(timeout):
		return false
	}
}

func (s *SchedulerV2) worker(id int) {
	// 退休路径会在锁内自己把计数减掉，其余任何退出路径（含 panic 逃逸）都由这里兜底归还名额，
	// 保证 liveWorkers 始终等于真实存活的 worker 数。
	retired := false
	defer func() {
		if !retired {
			s.releaseWorkerSlot()
		}
		s.wg.Done()
	}()

	for {
		if s.stopped.Load() {
			return
		}
		// 退休判断只发生在「取下一个任务之前」，因此调小并发数不会打断正在执行的任务。
		if s.retireWorkerIfSurplus() {
			retired = true
			log.Printf("scheduler v2 worker %d retired: concurrency limit was lowered", id)
			return
		}

		select {
		case <-s.stopCh:
			return
		case <-s.resizeCh:
			// 并发数刚被调小：回到循环顶部重新判断自己是否超编。
			continue
		case req := <-s.taskQueue:
			if s.stopped.Load() {
				return
			}
			select {
			case <-s.stopCh:
				return
			case <-s.rateLimiter:
			}
			if s.stopped.Load() {
				return
			}
			// 排队期间被用户停止（取消排队）的请求：直接丢弃，不占并发槽位。
			// 刻意不调 releaseQueuedTaskStatus：任务状态已由停止接口结算，
			// 截止线之后也可能已经有新的合法排队，这里再改状态会把它冲掉。
			if s.isQueuedRequestCanceled(req) {
				log.Printf("任务 %d 的排队请求已被取消，本次不执行", req.TaskID)
				continue
			}
			// 随机延迟必须在占用并发槽位之前完成，否则 max_concurrent_tasks 会被空等吃满。
			if s.deferForExecutionDelay(req) {
				continue
			}
			s.executeTask(req)
		}
	}
}

// deferForExecutionDelay 处理执行前的随机延迟：
// 需要等待时把请求交给 EnqueueDelayed 稍后重新入队，worker 立刻返回去取下一个请求，不占用并发槽位。
// 返回 true 表示本次请求已被推迟，调用方不应继续执行它。
func (s *SchedulerV2) deferForExecutionDelay(req *ExecutionRequest) bool {
	if req == nil || req.DelayResolved || s.handler == nil {
		return false
	}

	// 无论是否真的需要等待，都只判定一次，避免重新入队后反复延迟。
	req.DelayResolved = true

	delay := s.handler.ResolveExecutionDelay(req)
	if delay <= 0 {
		return false
	}

	log.Printf("task %d: delaying execution by %s before taking a concurrency slot", req.TaskID, delay)
	s.EnqueueDelayed(delay, func() *ExecutionRequest { return req })
	return true
}

// executeTask 阻塞到任务真正结束（含全部重试）才返回，worker 因此成为真实的并发闸门。
func (s *SchedulerV2) executeTask(req *ExecutionRequest) {
	if req == nil || req.Task == nil {
		return
	}

	goid, ok := s.acquireRunningSlot(req)
	if !ok {
		// 最大并发数现在靠 worker 阻塞实现，只会让请求排队、不会丢弃；
		// 走到这里的唯一原因是「不允许多实例」。日志必须说清是哪条规则，
		// 否则用户会误以为是并发数把任务吃掉了。
		log.Printf("任务 %d 本次触发被跳过：%s", req.TaskID, SkipReasonSingleInstance)
		// 这条分支是整个调度链路上唯一一处「返回正常、却既不执行也不留任何痕迹」的地方，
		// 用户看到的就是「点了运行提示已启动 / 到点了却什么都没发生」+ 日志一片空白。
		// 所以必须留一条看得见的记录，否则只能靠翻面板日志才知道原因。
		recordSkippedTrigger(req, SkipReasonSingleInstance)
		// 本次触发已经在生产端被置成「排队中」，这里不执行就必须放回去，
		// 否则任务会一直停在排队中假象上。
		releaseQueuedTaskStatus(req)
		return
	}
	defer s.removeRunningTask(req.TaskID, goid)

	// worker 阻塞化之后，它不再只是“派发线程”，而是一个并发名额。
	// 准备阶段（OnTaskScheduled / OnTaskExecuting / OnTaskStarted，内含多次 DB 调用与命令解析）
	// 一旦 panic 就会打穿 worker goroutine，那个名额将永久消失且无法恢复；
	// max_concurrent_tasks=1 时等于整个调度器直接停摆，只能重启面板。
	// runTask 内部已有自己的 recover，这里兜的是它之外的所有阶段。
	defer func() {
		if r := recover(); r != nil {
			log.Printf("task %d: scheduler stage panicked, worker recovered: %v", req.TaskID, r)
			if s.handler != nil {
				s.handler.OnTaskFailed(req, fmt.Errorf("任务调度阶段异常: %v", r))
			}
		}
	}()

	if s.handler == nil {
		return
	}

	s.handler.OnTaskScheduled(req)

	if err := s.handler.OnTaskExecuting(req); err != nil {
		s.handler.OnTaskFailed(req, err)
		return
	}

	s.handler.OnTaskStarted(req)
	s.handler.RunTask(req)
}

// acquireRunningSlot 在同一把写锁内完成“多实例检查 + 登记运行中”。
// 两步必须原子，否则两个 worker 可能同时通过检查、把不允许多实例的任务跑成两份。
// 返回的标识用于任务结束时精确移除自己的登记。
func (s *SchedulerV2) acquireRunningSlot(req *ExecutionRequest) (int64, bool) {
	s.runningLock.Lock()
	defer s.runningLock.Unlock()

	if !req.Task.AllowMultipleInstances && len(s.runningTasks[req.TaskID]) > 0 {
		return 0, false
	}

	goid := getGoroutineID()
	s.runningTasks[req.TaskID] = append(s.runningTasks[req.TaskID], goid)
	return goid, true
}

func (s *SchedulerV2) removeRunningTask(taskID uint, goid int64) {
	s.runningLock.Lock()
	defer s.runningLock.Unlock()

	goids := s.runningTasks[taskID]
	for i, id := range goids {
		if id == goid {
			s.runningTasks[taskID] = append(goids[:i], goids[i+1:]...)
			break
		}
	}

	if len(s.runningTasks[taskID]) == 0 {
		delete(s.runningTasks, taskID)
	}
}

func (s *SchedulerV2) Enqueue(req *ExecutionRequest) error {
	if s == nil || s.stopped.Load() {
		return fmt.Errorf("scheduler stopped")
	}

	// 首次入队才发号；随机延迟到期重新入队时沿用原号，
	// 否则「延迟期间被取消」的请求换了新号就会越过截止线，取消失效。
	// 必须在送进 channel 之前写好：送进去之后 worker 随时可能读它。
	if req != nil && req.queueSeq == 0 {
		req.queueSeq = s.enqueueSeq.Add(1)
	}

	select {
	case s.taskQueue <- req:
		return nil
	default:
		return fmt.Errorf("task queue is full")
	}
}

// CancelQueued 作废该任务此刻已经排上（含正在随机延迟中）的全部请求，之后新入队的请求不受影响。
// 做法是记下当前的入队序号作为截止线：序号不超过截止线的请求，worker 取到时 / 延迟到期时直接丢弃。
// 只负责调度器内存里的请求，不改任务状态，状态由调用方（停止接口）结算。
// worker 已经取走请求、还没交给执行器登记的那一小段窗口不在它的管辖内：那次执行会照常开跑，用户可以再停一次。
func (s *SchedulerV2) CancelQueued(taskID uint) {
	if s == nil || taskID == 0 {
		return
	}

	cutoff := s.enqueueSeq.Load()
	s.cancelLock.Lock()
	// 测试里有直接构造的 SchedulerV2（没走 NewSchedulerV2），这里按需补建 map。
	if s.cancelCutoff == nil {
		s.cancelCutoff = make(map[uint]uint64)
	}
	if cutoff > s.cancelCutoff[taskID] {
		s.cancelCutoff[taskID] = cutoff
	}
	s.cancelLock.Unlock()
}

// isQueuedRequestCanceled 判断这条排队请求是否已被 CancelQueued 作废。
// 没有入队序号的请求（没经过 Enqueue 的）一律视为有效。
func (s *SchedulerV2) isQueuedRequestCanceled(req *ExecutionRequest) bool {
	if s == nil || req == nil || req.queueSeq == 0 {
		return false
	}

	s.cancelLock.Lock()
	defer s.cancelLock.Unlock()
	return req.queueSeq <= s.cancelCutoff[req.TaskID]
}

// EnqueueDelayed 等待 delay 后重新入队；等待期间调度器被关停则直接放弃。
func (s *SchedulerV2) EnqueueDelayed(delay time.Duration, reqFunc func() *ExecutionRequest) {
	if s == nil || reqFunc == nil {
		return
	}

	go func() {
		timer := time.NewTimer(delay)
		defer timer.Stop()

		select {
		case <-s.stopCh:
			return
		case <-timer.C:
		}

		req := reqFunc()
		if req == nil {
			return
		}
		// 延迟期间被取消排队的请求不再入队；同 worker 里的丢弃一样，不动任务状态。
		if s.isQueuedRequestCanceled(req) {
			log.Printf("任务 %d 的排队请求在随机延迟期间已被取消，不再入队", req.TaskID)
			return
		}
		if err := s.Enqueue(req); err != nil {
			log.Printf("任务 %d 随机延迟结束后重新入队失败（本次不会执行）: %v", req.TaskID, err)
			// 生产端在首次入队成功时已经把任务置为「排队中」。
			// 延迟到期后重新入队失败意味着这次触发不会再被执行，
			// 必须把状态放回去，否则任务会一直停在 queued 假象上。
			releaseQueuedTaskStatus(req)
		}
	}()
}

// releaseQueuedTaskStatus 把「不会再被执行的排队请求」对应的任务状态从 queued 放回空闲状态。
// 只更新仍然停在 queued 的行，避免覆盖任务已经被其它触发跑起来后的真实状态。
func releaseQueuedTaskStatus(req *ExecutionRequest) {
	if req == nil || req.TaskID == 0 || database.DB == nil {
		return
	}

	if err := database.DB.Model(&model.Task{}).
		Where("id = ? AND status = ?", req.TaskID, model.TaskStatusQueued).
		Update("status", ResolveTaskInactiveStatus(req.Task)).Error; err != nil {
		log.Printf("task %d reset queued status failed: %v", req.TaskID, err)
	}
}

// SkipReasonSingleInstance 是「上一次还在跑、本次触发被多实例闸门拦下」的原因文案。
// 面板列表、任务详情和文档都引用这句话，改动时要一起改。
const SkipReasonSingleInstance = "上一次执行仍在进行中，且该任务未开启「允许多实例」，本次触发没有执行"

// SkipReasonMissedSchedule 是「计划时间点落在休眠 / 暂停期间、恢复后不补跑」的原因文案（issue #191）。
const SkipReasonMissedSchedule = "计划时间在设备休眠或面板暂停期间已错过，本次没有补跑"

// missedCronFireTolerance 是判断「定时触发迟到了」的容差。
// robfig/cron 的定时器在正常情况下只会晚几毫秒到几百毫秒；系统负载高、GC、数据库短暂卡顿
// 也可能再拖几秒。60 秒足够把这些正常抖动全部算作准点，又远小于休眠 / 进程暂停造成的延误
// （通常是几分钟到几小时）。也不能再大：每分钟一次的任务，容差超过 60 秒就怎么都判不出迟到了。
const missedCronFireTolerance = 60 * time.Second

// isMissedCronFire 判断这次 cron 回调是不是休眠 / 暂停 / 时钟前跳之后的迟到补跑。
//
// robfig/cron v3 的 run() 在定时器迟到时，会把所有 Next <= now 的条目各补跑一次。
// 判定不需要任何状态：从「现在往前推一个容差」开始找下一个计划时间点，
// 如果它比现在还晚，说明最近一个容差窗口里根本没有计划时间点，这次触发只能是迟到的补跑。
// 秒级任务（每秒 / 每几秒）窗口里总有计划时间点，永远不会被误判。
func isMissedCronFire(schedule cron.Schedule, firedAt time.Time) bool {
	if schedule == nil {
		return false
	}
	return schedule.Next(firedAt.Add(-missedCronFireTolerance)).After(firedAt)
}

// recordSkippedTrigger 把「到点了但这次没执行」的原因记在任务行上。
//
// 刻意**不**建 task_logs 行，尽管那样在日志页里更显眼：
//   - 跳过意味着压根没执行，建成日志会一并混进仪表板的「已终止」统计与耗时统计；
//   - 跳过记录的时间比它所阻塞的那次执行更晚，会顶掉「最近一次日志」，
//     用户点开日志看到的是「本次触发被跳过」，而不是真正的执行输出；
//   - 每分钟触发一次的任务撞上长跑任务，一次阻塞期能被拦几百次，还得额外做去重。
//
// 记成任务上的两个字段就没有这些问题：天然幂等（同一个任务反复写同一行）、
// 不需要去重、不进任何统计，列表与任务详情直接展示。
func recordSkippedTrigger(req *ExecutionRequest, reason string) {
	if req == nil || req.TaskID == 0 || database.DB == nil {
		return
	}

	if err := database.DB.Model(&model.Task{}).Where("id = ?", req.TaskID).Updates(map[string]interface{}{
		"last_skip_at":     time.Now(),
		"last_skip_reason": reason,
	}).Error; err != nil {
		log.Printf("任务 %d 记录跳过原因失败: %v", req.TaskID, err)
	}
}

func (s *SchedulerV2) AddJob(task *model.Task) error {
	// 调度器为 nil 时直接返回，与 HasJob / ScheduledEntryCount / Enqueue 一致：面板关停时 ShutdownSchedulerV2
	// 已经把全局调度器置空，还在跑的订阅拉取照样会自动添加任务；ddp 进程里调度器本来就没起。
	// 任务行已经在库里，面板下次启动时 InitSchedulerV2 会按库注册，这里不算失败。
	if s == nil {
		return nil
	}

	s.entryLock.Lock()
	defer s.entryLock.Unlock()

	if oldIDs, exists := s.entryMap[task.ID]; exists {
		for _, oldID := range oldIDs {
			if oldID != 0 {
				s.cron.Remove(oldID)
			}
		}
		delete(s.entryMap, task.ID)
	}

	// 只有「真正被禁用」才不再注册。
	// 刻意不写成 `!= TaskStatusEnabled`：排队中(0.5) 与 运行中(2) 是启用态任务的瞬时状态，
	// 而上面已经无条件把旧 entry 摘掉了 —— 一旦在这两个瞬间走到这里就直接 return，
	// 这个任务从此再也不会被 cron 触发，而且列表里依然显示「已启用 + 有下次运行时间」，
	// 用户完全无从察觉。编辑任务保存（handler/task_mutate.go 重载真实状态后调 UpdateJob）、
	// 订阅同步、备份恢复的 ReloadAllJobs 都可能正好撞上这两个瞬间。
	// 更坏的是复合后果：entry 没了 -> HasJob 为 false -> 本次跑完时 ResolveTaskInactiveStatus
	// 会把「运行中 + 没有 job」判成已禁用，等于编辑一次正在跑的任务就把它静默关掉了。
	//
	// 「运行中被禁用、等这次跑完再生效」的任务同样不能挂回去：它的 status 还停在运行中，
	// 但用户的意图已经是禁用。漏掉这一条的话，只要中途有任何一次 AddJob（编辑保存、订阅同步、
	// 备份恢复的全量重载）把条目加回来，这个任务就会带着活着的 cron 条目落成「已禁用」，
	// 之后一直按点被触发执行 —— 比原来的缺陷更糟。
	// 禁用中的任务被手动运行（RunNow 打的是同一笔标记，issue #133）同理：排队 / 运行期间编辑保存一次，
	// 不能把它重新注册回去。
	// 标记只在排队中 / 运行中作数（pendingDisableInEffect）：status 已经是明确的启用时以 status 为准，
	// 残留的标记不能把一条被显式启用的任务挡在调度器外面。
	if task.Status == model.TaskStatusDisabled || pendingDisableInEffect(task) {
		return nil
	}
	if !task.UsesCronSchedule() {
		s.entryMap[task.ID] = []cron.EntryID{}
		return nil
	}

	expressions := panelcron.SplitExpressions(task.CronExpression)
	if len(expressions) == 0 {
		return fmt.Errorf("invalid cron expression")
	}

	taskID := task.ID
	entryIDs := make([]cron.EntryID, 0, len(expressions))
	for _, expression := range expressions {
		schedule, err := panelcron.ParseSchedule(expression)
		if err != nil {
			for _, entryID := range entryIDs {
				s.cron.Remove(entryID)
			}
			return fmt.Errorf("invalid cron expression: %w", err)
		}

		entryID := s.cron.Schedule(schedule, cron.FuncJob(func() {
			// 先判是不是休眠 / 暂停之后迟到的补跑（issue #191），放在读库之前：
			// 唤醒那一刻往往一批任务同时补跑，没必要先把它们各读一遍库。
			firedAt := time.Now()
			if isMissedCronFire(schedule, firedAt) && model.GetRegisteredConfigBool("skip_missed_schedules") {
				log.Printf("任务 %d 本次定时触发被跳过：%s", taskID, SkipReasonMissedSchedule)
				// 不入队、不改 status，只在任务上留一条跳过原因，任务详情里能看到。
				recordSkippedTrigger(&ExecutionRequest{TaskID: taskID}, SkipReasonMissedSchedule)
				return
			}

			var t model.Task
			database.DB.First(&t, taskID)
			req := &ExecutionRequest{
				TaskID:      taskID,
				Task:        &t,
				TriggerType: TriggerTypeCron,
				RetryIndex:  0,
			}
			if err := s.Enqueue(req); err != nil {
				log.Printf("任务 %d 定时触发入队失败（本次不会执行）: %v", taskID, err)
				return
			}
			database.DB.Model(&model.Task{}).Where("id = ? AND status != ?", taskID, model.TaskStatusRunning).Update("status", model.TaskStatusQueued)
		}))
		entryIDs = append(entryIDs, entryID)
	}

	s.entryMap[task.ID] = entryIDs

	if oldStopIDs, exists := s.stopEntryMap[task.ID]; exists {
		for _, id := range oldStopIDs {
			if id != 0 {
				s.cron.Remove(id)
			}
		}
		delete(s.stopEntryMap, task.ID)
	}
	if task.StopSchedule != "" {
		stopExprs := panelcron.SplitExpressions(task.StopSchedule)
		stopIDs := make([]cron.EntryID, 0, len(stopExprs))
		for _, expr := range stopExprs {
			schedule, err := panelcron.ParseSchedule(expr)
			if err != nil {
				continue
			}
			stopID := s.cron.Schedule(schedule, cron.FuncJob(func() {
				s.stopTaskBySchedule(taskID)
			}))
			stopIDs = append(stopIDs, stopID)
		}
		if len(stopIDs) > 0 {
			s.stopEntryMap[task.ID] = stopIDs
		}
	}

	return nil
}

func (s *SchedulerV2) stopTaskBySchedule(taskID uint) {
	stopped := false
	executor := GetTaskExecutor()
	if executor != nil {
		stopped = executor.StopTask(taskID)
	}

	var task model.Task
	if database.DB.First(&task, taskID).Error != nil {
		return
	}
	// #159 修复 B：执行器认领了这次停止（StopTask 返回 true），就已经对整组发过 TERM、安排了 5 秒后的 KILL，
	// 这里不能再按库里的 PID 补一刀：立即 SIGKILL 会让宽限形同虚设，再发一个 TERM 会打断脚本正在跑的收尾。
	// 只有执行器不认识这次执行（例如 ddp task run 在别的进程里跑起来的）时才按 PID 兜底，同样先 TERM。
	if !stopped && task.PID != nil && *task.PID > 0 {
		// 定时停止按 PID 兜底时也要先打停止标记，避免被结算成普通脚本失败。
		markManualStop(taskID)
		TerminateProcessByPid(*task.PID)
	}
	if task.Status == model.TaskStatusRunning {
		inactiveStatus := ResolveTaskInactiveStatus(&task)
		database.DB.Model(&task).Updates(map[string]interface{}{
			"status":          inactiveStatus,
			"last_run_status": model.RunAborted,
			"pid":             nil,
			"log_path":        nil,
		})
		stopLogStatus := model.LogStatusAborted
		var runningLog model.TaskLog
		if err := database.DB.Where("task_id = ? AND status = ?", taskID, model.LogStatusRunning).
			Order("started_at DESC").First(&runningLog).Error; err == nil {
			now := time.Now()
			duration := now.Sub(runningLog.StartedAt).Seconds()
			if duration < 0 {
				duration = 0
			}
			// 定时停止也先把运行中日志收口；如果执行器随后完成，会按 Aborted 同一口径再次写入，不会冲突。
			database.DB.Model(&runningLog).Updates(map[string]interface{}{
				"status":   stopLogStatus,
				"ended_at": now,
				"duration": duration,
			})
			// 如果执行器没有机会回写，任务详情也能立刻看到“已终止”和本次耗时。
			database.DB.Model(&task).Updates(map[string]interface{}{
				"last_run_status":   model.RunAborted,
				"last_running_time": duration,
			})
		}
		log.Printf("task %d stopped by scheduled stop rule", taskID)
	}
}

func (s *SchedulerV2) UpdateJob(task *model.Task) error {
	return s.AddJob(task)
}

func (s *SchedulerV2) RemoveJob(taskID uint) {
	// 调度器为 nil 时没有条目可摘，直接返回（理由同 AddJob）。
	if s == nil {
		return
	}

	s.entryLock.Lock()
	defer s.entryLock.Unlock()

	if entryIDs, exists := s.entryMap[taskID]; exists {
		for _, entryID := range entryIDs {
			if entryID != 0 {
				s.cron.Remove(entryID)
			}
		}
		delete(s.entryMap, taskID)
	}
	if stopIDs, exists := s.stopEntryMap[taskID]; exists {
		for _, id := range stopIDs {
			if id != 0 {
				s.cron.Remove(id)
			}
		}
		delete(s.stopEntryMap, taskID)
	}
}

func (s *SchedulerV2) HasJob(taskID uint) bool {
	if s == nil {
		return false
	}

	s.entryLock.RLock()
	defer s.entryLock.RUnlock()

	_, exists := s.entryMap[taskID]
	return exists
}

// ScheduledEntryCount 返回该任务当前在 cron 里真正挂了几个触发条目。
// 和 HasJob 的区别很关键：非 cron 类型的任务也会在 entryMap 里留一个空切片（见 AddJob），
// HasJob 对它返回 true，但它一个 cron entry 都没有、永远不会自动触发。
// 任务列表用这个数来判断「显示着下次运行时间、实际却不会跑」的静默失联状态。
// 返回 -1 表示这个任务压根不在调度器里（从未注册或已被 RemoveJob 摘掉）。
func (s *SchedulerV2) ScheduledEntryCount(taskID uint) int {
	if s == nil {
		return -1
	}

	s.entryLock.RLock()
	defer s.entryLock.RUnlock()

	entryIDs, exists := s.entryMap[taskID]
	if !exists {
		return -1
	}
	return len(entryIDs)
}

func (s *SchedulerV2) RunNow(taskID uint) error {
	var task model.Task
	if err := database.DB.First(&task, taskID).Error; err != nil {
		return err
	}

	req := &ExecutionRequest{
		TaskID:      taskID,
		Task:        &task,
		TriggerType: TriggerTypeManual,
		RetryIndex:  0,
	}

	// 禁用中的任务也允许手动运行（handler 只拒绝「正在运行」），但这次运行不能顺手把它启用（issue #133）。
	// 排队 / 运行期间 status 会被改写成 0.5 / 2，和启用任务一模一样；原来「跑完回到禁用」只靠
	// 「调度器里没有这条任务」反推，而运行期间只要编辑保存一次（task_mutate 重载出 status=2 再 UpdateJob），
	// AddJob 就会把它重新注册进调度器 —— 跑完被结算成启用、cron 条目也是活的，任务被静默重新启用。
	// 所以入队前把「这次跑完仍是禁用」记成显式的待禁用标记：AddJob 认它不再注册，
	// 执行结束 / 准备失败 / 停止 / 排队中被停止都认它落回禁用，用户点「启用」时照旧清掉。
	// 批量运行、`ddp task run` 都走这里，一起覆盖。
	// 已经有标记（更早一次、还没结算的运行打的）就不重打，入队失败时也只撤回自己这次打的。
	markedPendingDisable := false
	if task.Status == model.TaskStatusDisabled && !hasPendingDisable(&task) {
		MarkPendingDisable(taskID)
		markedPendingDisable = true
	}

	// 请求里这份快照要和下面写进库的「排队中」对齐（必须在入队前改，入队后 worker 可能已经在读它）。
	// 准备阶段失败（OnTaskFailed）与放弃执行（releaseQueuedTaskStatus）都直接拿这份快照结算；
	// 停在「禁用」的话会被一律判成禁用 —— 排队期间用户点了「启用」（撤掉标记、注册回调度器），
	// 结果却是库里写着禁用、cron 条目活着，到点照样触发。对齐成排队中之后，
	// 结算走 ResolveTaskInactiveStatus 的排队中分支：有标记（没人启用）落回禁用，没有标记回到启用。
	// 正在运行的任务 handler 已经拒绝了，这里照 UPDATE 的条件保持原样。
	if task.Status != model.TaskStatusRunning {
		task.Status = model.TaskStatusQueued
	}

	if err := s.Enqueue(req); err != nil {
		// 这次根本没入队、也就不会有结算，刚打的标记必须撤回，否则会一直挂在任务上：
		// 等这条任务哪天被别的路径写回启用、再进入排队 / 运行时，会被错当成禁用意图。
		if markedPendingDisable {
			ClearPendingDisable(taskID)
		}
		return err
	}

	database.DB.Model(&model.Task{}).Where("id = ? AND status != ?", taskID, model.TaskStatusRunning).Update("status", model.TaskStatusQueued)
	return nil
}

func (s *SchedulerV2) GetQueueLength() int {
	return len(s.taskQueue)
}

func (s *SchedulerV2) GetRunningCount() int {
	s.runningLock.RLock()
	defer s.runningLock.RUnlock()

	count := 0
	for _, goids := range s.runningTasks {
		count += len(goids)
	}
	return count
}

func (s *SchedulerV2) GetHandler() SchedulerEventHandler {
	return s.handler
}

func (s *SchedulerV2) EnqueueStartupTasks() int {
	if s == nil {
		return 0
	}

	today := time.Now().Format("2006-01-02")
	var tasks []model.Task
	database.DB.
		Where("status = ? AND task_type = ?", model.TaskStatusEnabled, model.TaskTypeStartup).
		// 开机运行任务按“自动触发日期”限流：同一天只自动入队一次，手动运行走 RunNow，不受这里影响。
		Where("last_startup_auto_run_date IS NULL OR last_startup_auto_run_date <> ?", today).
		Order("sort_order ASC, created_at ASC, id ASC").
		Find(&tasks)

	count := 0
	for i := range tasks {
		task := tasks[i]
		req := &ExecutionRequest{
			TaskID:      task.ID,
			Task:        &task,
			TriggerType: TriggerTypeStartup,
			RetryIndex:  0,
		}
		if err := s.Enqueue(req); err != nil {
			log.Printf("开机任务 %d 入队失败（本次不会执行）: %v", task.ID, err)
			continue
		}

		updates := map[string]interface{}{
			"last_startup_auto_run_date": today,
		}
		if task.Status != model.TaskStatusRunning {
			updates["status"] = model.TaskStatusQueued
		}
		if err := database.DB.Model(&model.Task{}).Where("id = ?", task.ID).Updates(updates).Error; err != nil {
			log.Printf("startup task %d mark auto run date failed: %v", task.ID, err)
		}
		count++
	}

	return count
}

func (s *SchedulerV2) ReloadAllJobs() {
	var tasks []model.Task
	// 与 AddJob 的早退条件保持同一口径：排队中/运行中的任务也要重新注册，
	// 否则备份恢复恰好撞上有任务在跑时，那条任务会连 entry 一起丢掉。
	database.DB.Where("status <> ?", model.TaskStatusDisabled).Find(&tasks)

	// 刻意不先清空 entryMap 再逐条重建：AddJob 本来就会先摘掉这个任务的旧条目再挂新的，
	// 提前清空只会多出一个「所有任务都查不到条目」的空窗口 ——
	// 恰好在这期间刷新任务列表，整屏都会误报「未注册到调度器」。
	// 改成先逐条重建、最后再摘掉这次没出现的（已删除 / 已禁用），中间任何一刻都不会出现空窗。
	reloaded := make(map[uint]struct{}, len(tasks))
	for i := range tasks {
		reloaded[tasks[i].ID] = struct{}{}
		if err := s.AddJob(&tasks[i]); err != nil {
			log.Printf("任务 %d 重新注册调度失败: %v", tasks[i].ID, err)
		}
	}

	s.entryLock.RLock()
	stale := make([]uint, 0, len(s.entryMap))
	for taskID := range s.entryMap {
		if _, ok := reloaded[taskID]; !ok {
			stale = append(stale, taskID)
		}
	}
	s.entryLock.RUnlock()

	for _, taskID := range stale {
		s.RemoveJob(taskID)
	}

	log.Printf("scheduler reloaded: %d jobs, %d stale removed", len(tasks), len(stale))
}

func getGoroutineID() int64 {
	return time.Now().UnixNano()
}
