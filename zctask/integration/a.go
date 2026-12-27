package integration

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	"github.com/buexplain/zckg/zcquit"
	"github.com/buexplain/zckg/zctask"
)

var queue *zctask.Queue

func init() {
	//初始化队列
	queue = zctask.New(nil, "test")
	//注册消费者必须在 Run 之前完成；失败直接暴露为启动错误
	if err := queue.Handle(NewSendEmail()); err != nil {
		panic(err)
	}
	go func() {
		//启动队列
		_ = queue.Run(zcquit.GetCtx())
	}()
}

// 测试发送一条task
func test() {
	se := NewSendEmail()
	se.Email = "buexplain@qq.com"
	_, _ = queue.Enqueue(context.Background(), se, zctask.WithDelay(5*time.Second))
}

// SendEmail payload 中保留 pattern，方便日志排查；队列路由以 Pattern() 抽取的信封字段为准。
type SendEmail struct {
	Email string `json:"email"`
	zctask.Task
}

func NewSendEmail() *SendEmail {
	return &SendEmail{
		Task: zctask.Task{
			PatternName: "send:email",
		},
	}
}

func (r *SendEmail) Payload() ([]byte, error) {
	return json.Marshal(r)
}

// Handle 的 receiver 是注册的原型；task 是框架按原型类型反序列化后的任务对象。
func (r *SendEmail) Handle(ctx context.Context, task zctask.TaskInterface) error {
	se, ok := task.(*SendEmail)
	if !ok {
		return zctask.Permanent(fmt.Errorf("SendEmail.Handle: 非预期的任务类型 %T", task))
	}
	fmt.Println("即将发送邮件：", se.Email)
	return nil
}
