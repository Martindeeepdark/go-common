package snowflake

import (
	"fmt"
	"sync"
	"time"

	"github.com/sony/sonyflake"
)

var (
	defaultFlake *Flake
	defaultErr   error
	once         sync.Once
)

type Option func(*config)

type config struct {
	startTime time.Time
	machineID func() (uint16, error)
}

func WithStartTime(t time.Time) Option {
	return func(c *config) { c.startTime = t }
}

func WithMachineID(fn func() (uint16, error)) Option {
	return func(c *config) { c.machineID = fn }
}

// InitDefault 配置进程内默认发号器。首次调用固定配置，启动时可检查初始化错误。
func InitDefault(opts ...Option) error {
	once.Do(func() { defaultFlake, defaultErr = New(opts...) })
	return defaultErr
}

// Init 保留现有接口。允许应用在第一次发号前显式指定机器 ID。
func Init(opts ...Option) {
	if err := InitDefault(opts...); err != nil {
		panic(err)
	}
}

func NewID() int64 {
	Init()
	return defaultFlake.MustNewID()
}

type Flake struct {
	sf *sonyflake.Sonyflake
}

func New(opts ...Option) (*Flake, error) {
	cfg := config{
		startTime: time.Date(2024, 1, 1, 0, 0, 0, 0, time.UTC),
	}
	for _, opt := range opts {
		opt(&cfg)
	}

	sf, err := sonyflake.New(sonyflake.Settings{
		StartTime: cfg.startTime,
		MachineID: cfg.machineID,
	})
	if err != nil {
		return nil, fmt.Errorf("snowflake: %w", err)
	}
	return &Flake{sf: sf}, nil
}

func (f *Flake) NewID() (int64, error) {
	id, err := f.sf.NextID()
	if err != nil {
		return 0, fmt.Errorf("snowflake: %w", err)
	}
	return int64(id), nil
}

func (f *Flake) MustNewID() int64 {
	id, err := f.NewID()
	if err != nil {
		panic(err)
	}
	return id
}

func Decompose(id int64) map[string]uint64 {
	return sonyflake.Decompose(uint64(id))
}
