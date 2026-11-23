# 零基础学习 · 让后台慢慢完成任务

用户发送一句话后，需要尽快看到结果。统计加一和准备图片缩略图可以稍后完成。E01、E02 给这些工作安排了两处存放位置。MySQL 负责记住有哪些任务和哪些已经完成。RabbitMQ 负责把待办交给后台。完整部署和接口参数见[技术手册](../backend/e01-e02.md)。

## 1 · Outbox 和事务

设想柜台既要把一件事情登记到账本，也要放一张待办单。**事务**保证这两处一起成功或一起撤回。项目中，`usage_entries` 是统计事件原始记录，`async_jobs` 同时是待办和处理回执。Outbox 指待发任务的存放处。下面是记录一个统计事件的代码节选。

```go
if err := tx.Clauses(clause.OnConflict{DoNothing: true}).Create(&entry).Error; err != nil {
    return err
}
if s.config.RabbitMQURL != "" {
    return enqueueAsyncJob(tx, entry.ID, entry.UserID, jobUsage, entry.ID)
}
```

这里的 `tx` 是同一个 MySQL 事务。第一段插入统计事件，遇到相同主键会保留旧行。第二段启用 MQ 时写任务。任一写入出错，外层事务可以撤回。保存成功后，RabbitMQ 就算暂时断网，任务依然躺在 MySQL 里。代码见 [usage.go](../../internal/server/usage.go)。

## 2 · 认识发布、消费和两次确认

```mermaid
flowchart LR
    HTTP["原版 HTTP 请求"] --> TX["一次 MySQL 事务<br/>业务记录与 Outbox"]
    TX --> Relay["后台投递器"]
    Relay --> MQ["RabbitMQ 持久队列"]
    MQ --> Worker["Go 消费者"]
    Worker --> Result["MySQL 结果与完成状态"]
    Result --> API["管理员报表或图片接口"]
```

投递器向 RabbitMQ **发布**事件 ID。RabbitMQ 回 **publisher confirm**，表示消息进入持久队列。后台 **消费**这条消息，在 MySQL 提交结果后才回 **consumer ACK**。两次确认各自负责一个环节。任何一段连接断开，都存在“其实已经成功，确认却没回来”的情况，项目允许同一 ID 再来一次。

## 3 · 重复消息为什么只加一次

同一张待办单可能从队列里出来两回。单子编号也就是 `eventId`。下面的逻辑发生在一个消费事务里。

```go
err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).
    Take(&job, "id = ?", id).Error
if errors.Is(err, gorm.ErrRecordNotFound) {
    return nil
}
if err != nil || job.Status != "sent" {
    return err
}
```

`FOR UPDATE` 给这一行上锁。第一份任务加计数并改为 `done` 后，第二份任务获得锁时看到新的状态。此时 `err` 是 `nil`，表示没有错误，外层可以回 ACK。计数和完成状态在同一个事务里一起保存。这种重复执行产生相同结果的性质叫作**幂等**。读 [applyAsyncJob 和 aggregateUsageEvent](../../internal/server/async_jobs.go)。

管理员打开 `GET /api/v2/admin/usage/async-daily`。Go 验证登录权限，按 UTC 日期查询已经聚合好的数据，再把 JSON 发回来。当天刚产生的数据可能晚一点出现在列表里，这叫作**最终一致性**。可同时查看后台任务与原版详细报表，理解最新一条记录何时到达汇总视图。

## 4 · 缩略图怎样接回原接口

上传图片之后，MySQL 先记住原图的文件 ID，后台稍后生成较小的 PNG。原版 App 依然打开原来的缩略图地址。Go 先确认来访者有权访问会话。有后台生成的图片时直接读缓存，缓存还没生成时用原图按需缩放。这两条路径复用同一段缩图代码，因此能生成相同的结果。读 [persistAttachments、serveThumbnail 和 renderThumbnail](../../internal/server/attachments.go)。

如果后台找不到原图，就等一会儿再试。三次失败进入**死信**，意思是这张待办单先放到待检查的抽屉。管理员修好原因后，可以用 `POST /api/v2/admin/jobs/{eventId}/replay` 把同一张待办单放回队列。HTTP 202 表示请求已接纳，处理仍在后台继续。用 `GET /api/v2/admin/jobs/{eventId}` 可以看到任务是否已经完成。

## 5 · 动手看一次恢复

在隔离的 Compose 项目练习时，上传一张图片然后查看缩图。停止 RabbitMQ 后再上传一张，同时观察健康接口和缩图仍能响应。启动 RabbitMQ，查询每日统计，等待新增记录出现。想看死信和重放的完整过程，可读真实集成测试中暂时移走原图、重试三次、放回原图后重新生成的片段。 [集成测试](../../internal/server/async_integration_test.go)
