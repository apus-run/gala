// Command scopedjob schedules a morning brief at 09:00 UTC, Monday through Friday.
package main

import (
	"context"
	"fmt"
	"log"
	"os"
	"os/signal"

	"github.com/apus-run/gala/components/task/cron"
	"github.com/apus-run/gala/components/task/job"
	"github.com/apus-run/gala/pkg/scope"
)

const briefName = "morning-brief"

func addMorningBrief(appCtx context.Context, c *cron.Cron, registry *job.Registry) error {
	return c.Add(briefName, cron.WeekdaysAt(9, 0), func() {
		if err := registry.Run(scope.New(appCtx), job.Invocation{Name: briefName}); err != nil {
			log.Printf("%s failed: %v", briefName, err)
		}
	})
}

func main() {
	appCtx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()

	registry := job.NewRegistry()
	if err := registry.Register(briefName, func(ctx context.Context) error {
		inv, _ := job.FromContext(ctx)
		_, err := fmt.Println("正在生成晨报", inv.Name)
		return err
	}); err != nil {
		log.Fatal(err)
	}

	c := cron.New()
	if err := addMorningBrief(appCtx, c, registry); err != nil {
		log.Fatal(err)
	}
	log.Printf("下次晨报 %s", c.Jobs()[0].NextRun)
	c.Start()
	<-appCtx.Done()
	if err := c.Shutdown(context.Background()); err != nil {
		log.Fatal(err)
	}
}
