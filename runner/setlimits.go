/******************************************************************************
 * Copyright (c) 2025-2026 Tenebris Technologies Inc.                         *
 * Please see the LICENSE file for details                                    *
 ******************************************************************************/

package runner

import (
	"fmt"
	"strings"
	"sync"

	"go.bison9.com/maestro/global"
	"go.bison9.com/maestro/tasks"
)

// taskSetLimits gives the limits of each task set of a run. A run covering
// several task sets applies each set's own limits to its tasks.
type taskSetLimits struct {
	r       *Runner
	project string

	mu    sync.Mutex
	bySet map[string]global.Limits // resolved, with defaults applied
}

// newTaskSetLimits returns the limits of the task sets in list; a set not in
// it (created while the run goes on) is read when first asked for.
func (r *Runner) newTaskSetLimits(project string, list *tasks.TaskSetListResult) *taskSetLimits {
	l := &taskSetLimits{r: r, project: project, bySet: make(map[string]global.Limits)}
	if list != nil {
		for _, ts := range list.TaskSets {
			l.bySet[ts.Path] = l.resolve(ts.Limits)
		}
	}
	return l
}

// resolve applies the fallbacks: a set that sets neither max_worker nor
// max_qa uses the runner configuration's limits; defaults fill the rest.
func (l *taskSetLimits) resolve(limits global.Limits) global.Limits {
	if limits.MaxWorker == 0 && limits.MaxQA == 0 {
		limits = l.r.config.Runner().Limits
	}
	return limits.WithDefaults()
}

// forSet returns the limits of the task set at path.
func (l *taskSetLimits) forSet(path string) global.Limits {
	l.mu.Lock()
	defer l.mu.Unlock()
	if limits, ok := l.bySet[path]; ok {
		return limits
	}
	var own global.Limits
	if ts, err := l.r.tasks.GetTaskSet(l.project, path); err == nil {
		own = ts.Limits
	} else {
		l.r.logger.Warnf("Task set %s: cannot read its limits, using the configured ones: %v", path, err)
	}
	limits := l.resolve(own)
	l.bySet[path] = limits
	return limits
}

// describe says which limits the tasks run under, for the run's start line:
// "limits: worker=2, qa=2" when they share them, otherwise each set's.
func (l *taskSetLimits) describe(eligible []*global.Task, setOf map[string]string) string {
	var paths []string
	seen := make(map[string]bool)
	for _, task := range eligible {
		if path := setOf[task.UUID]; !seen[path] {
			seen[path] = true
			paths = append(paths, path)
		}
	}
	if len(paths) == 0 {
		return "no tasks"
	}
	first := l.forSet(paths[0])
	parts := make([]string, 0, len(paths))
	same := true
	for _, path := range paths {
		limits := l.forSet(path)
		same = same && limits.MaxWorker == first.MaxWorker && limits.MaxQA == first.MaxQA
		parts = append(parts, fmt.Sprintf("%s worker=%d qa=%d", path, limits.MaxWorker, limits.MaxQA))
	}
	if same {
		return fmt.Sprintf("limits: worker=%d, qa=%d", first.MaxWorker, first.MaxQA)
	}
	return "limits per task set: " + strings.Join(parts, ", ")
}
