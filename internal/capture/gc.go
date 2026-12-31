package capture

import (
	"bufio"
	"bytes"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"time"

	"yc-agent/internal/capture/executils"
	"yc-agent/internal/config"
	"yc-agent/internal/logger"

	"github.com/bmatcuk/doublestar/v4"
)

type GC struct {
	Capture
	Pid      int
	JavaHome string
	DockerID string
	GCPath   string
}

func (t *GC) Run(cctx CaptureContext) (result Result, err error) {
	fileName := filepath.Join(cctx.Dir, "gc.log")
	var gcFile *os.File

	gcFile, err = ProcessGCLogFile(t.GCPath, fileName, t.DockerID, t.Pid)
	if err != nil {
		logger.Log("process log file failed %s, err: %s", t.GCPath, err.Error())
	}

	if gcFile == nil && t.Pid > 0 {
		// Attempt 5: jstat (skip in MinimalTouch mode)
		if config.GlobalConfig.MinimalTouch {
			logger.Log("MinimalTouch mode: skipping jstat GC capture (60-second sampling)")
		} else {
			logger.Log("Trying to capture gc log using jstat...")
			// 30 samples, 2 seconds apart: jstat runs for about a minute by
			// design, so its time limit is that plus -cmdTimeout.
			gcFile, err = executils.CommandCombinedOutputToFile(fileName,
				executils.Command{path.Join(config.GlobalConfig.JavaHomePath, "/bin/jstat"), "-gc", "-t", strconv.Itoa(t.Pid), "2000", "30"}, executils.SudoHooker{PID: t.Pid},
				executils.RunTime(60*time.Second))
			if err != nil {
				logger.Log("jstat failed cause %s", err.Error())
			}
		}

		// Attempt 6a: jattach (skip in MinimalTouch mode - uses jcmd GC.class_stats, which is CPU-intensive and forces a full GC)
		if gcFile == nil && !config.GlobalConfig.MinimalTouch {
			logger.Log("Trying to capture gc log using jattach...")
			gcFile, err = executils.CommandCombinedOutputToFile(fileName,
				executils.Command{executils.Executable(), "-p", strconv.Itoa(t.Pid), "-gcCaptureMode"}, executils.EnvHooker{"pid": strconv.Itoa(t.Pid)}, executils.SudoHooker{PID: t.Pid})
			if err != nil {
				logger.Log("jattach failed cause %s", err.Error())
			}
		}

		// Attempt 6b: tmp jattach (skip in MinimalTouch mode - uses jcmd GC.class_stats, which is CPU-intensive and forces a full GC)
		if gcFile == nil && !config.GlobalConfig.MinimalTouch {
			logger.Log("Trying to capture gc log using tmp jattach...")
			var tempPath string
			tempPath, err = executils.Copy2TempPath()
			if err != nil {
				// Don't return early: still post (empty) gc data so the server gets a result.
				logger.Log("Failed to Copy2TempPath with err %v", err)
			} else {
				gcFile, err = executils.CommandCombinedOutputToFile(fileName,
					executils.Command{tempPath, "-p", strconv.Itoa(t.Pid), "-gcCaptureMode"}, executils.EnvHooker{"pid": strconv.Itoa(t.Pid)}, executils.SudoHooker{PID: t.Pid})
				if err != nil {
					logger.Log("tmp jattach failed cause %s", err.Error())
				}
			}
		}

		if config.GlobalConfig.MinimalTouch && gcFile == nil {
			logger.Log("MinimalTouch mode: skipping jattach GC capture for pid %d (uses jcmd GC.class_stats, which is CPU-intensive and forces a full GC)", t.Pid)
		}

		if gcFile != nil {
			t.GCPath = fileName
			logger.Log("gc log set to %s", t.GCPath)
		}
	}

	if gcFile != nil {
		defer func() {
			_ = gcFile.Close()
		}()
	}

	result.Msg, result.Ok = PostData(t.Endpoint(), "gc", gcFile)
	result.Artifacts = newArtifact(gcFile, "dt=gc", UploadPolicy{})
	absGCPath, err := filepath.Abs(t.GCPath)
	if err != nil {
		absGCPath = fmt.Sprintf("path %s: %s", t.GCPath, err.Error())
	}
	result.Msg += "\n\nGC Path: " + absGCPath
	return
}

// GetGlobPatternFromGCPath converts GCPath to a glob pattern
// /tmp/buggyapp-%p-%t.log to /tmp/buggyapp-*1234-*.log
// /tmp/buggyapp-%pid-%t.log to /tmp/buggyapp-1234-*.log
func GetGlobPatternFromGCPath(gcPath string, pid int) string {
	pattern := strings.Replace(gcPath, `%pid`, ""+strconv.Itoa(pid), 1)

	// Dump counter
	pattern = strings.ReplaceAll(pattern, `%seq`, "???")
	// msec counter
	pattern = strings.ReplaceAll(pattern, `%tick`, "*")
	// User name, i.e: root
	pattern = strings.ReplaceAll(pattern, `%uid`, "*")
	// Last dump
	pattern = strings.ReplaceAll(pattern, `%last`, "*")

	// `*{pid}` so that it covers 2 conditions: %p->1234, or %p->pid1234
	// -Xloggc:/home/ec2-user/buggyapp/gc.%p.log
	// /home/ec2-user/buggyapp/gc.2843.log
	// or
	// /home/ec2-user/buggyapp/gc.pid2843.log
	pattern = strings.Replace(pattern, `%p`, "*"+strconv.Itoa(pid), 1)

	// %t is replaced with a date string
	// JVM updates /tmp/jvm-%t.log to /tmp/jvm-2023-10-28_09-07-59.log.
	// So, replace %t with % to match all.
	pattern = strings.ReplaceAll(pattern, "%t", "????-??-??_??-??-??")

	// Year (4 digits)
	pattern = strings.ReplaceAll(pattern, `%Y`, "????")
	// Year (2 digits)
	pattern = strings.ReplaceAll(pattern, `%y`, "??")
	// Month (2 digits)
	pattern = strings.ReplaceAll(pattern, `%m`, "??")
	// Day of the month (2 digits)
	pattern = strings.ReplaceAll(pattern, `%d`, "??")
	// Hour (2 digits)
	pattern = strings.ReplaceAll(pattern, `%H`, "??")
	// Minute (2 digits)
	pattern = strings.ReplaceAll(pattern, `%M`, "??")
	// Second (2 digits)
	pattern = strings.ReplaceAll(pattern, `%S`, "??")

	return pattern
}

func GetLatestFileFromGlobPattern(globPattern string) (string, error) {
	globFiles, err := doublestar.FilepathGlob(globPattern, doublestar.WithFilesOnly(), doublestar.WithNoFollow())

	if err != nil {
		logger.Log("GetLatestFileFromGlobPattern: error on expanding %%t, pattern:%s, err:%s", globPattern, err)
		return "", err
	}

	// descending
	sort.Slice(globFiles, func(i, j int) bool {
		fileNameI := filepath.Base(globFiles[i])
		fileNameJ := filepath.Base(globFiles[j])
		return strings.Compare(fileNameI, fileNameJ) > 0
	})

	if len(globFiles) == 0 {
		logger.Log("No file found from glob %s", globPattern)
		return "", fmt.Errorf("no file found from glob %s", globPattern)
	}

	return filepath.FromSlash(globFiles[0]), nil
}

func ProcessGCLogFile(gcPath string, out string, dockerID string, pid int) (gc *os.File, err error) {
	if len(gcPath) == 0 {
		return
	}

	originalGcPath := gcPath

	// /tmp/buggyapp-%p-%t.log -> /tmp/buggyapp-*-*.log
	if strings.Contains(gcPath, "%") {
		globPattern := GetGlobPatternFromGCPath(gcPath, pid)
		logger.Log("Finding GC log gcPath=%s glob=%s", gcPath, globPattern)

		latestFile, err := GetLatestFileFromGlobPattern(globPattern)
		if err == nil && gcPath != latestFile {
			gcPath = latestFile
			logger.Log("gcPath is updated from %s to %s", originalGcPath, latestFile)
		}

		// Handle a condition in some JVM versions such as OpenJ9,
		// where using rotation, /tmp/buggyapp-*-*.log doesn't exist, but /tmp/buggyapp-*-*.log.001 does.
		if latestFile == "" {
			// To find one of the rotation file
			globPattern += ".*"
			logger.Log("Retry finding GC log gcPath=%s glob=%s", gcPath, globPattern)

			latestFile, err = GetLatestFileFromGlobPattern(globPattern)
			if err == nil && gcPath != latestFile {
				// Trim extension so that the behavior is the same as the above logic (the initial attempt):
				// returns /tmp/buggyapp-*-*.log excluding the .001
				// The .001 will be handled by the same code in the following lines
				gcPath = strings.TrimSuffix(latestFile, filepath.Ext(latestFile))
				logger.Log("gcPath is updated from %s to %s", originalGcPath, gcPath)
			}
		}
	}

	// Attempt to find the latest file in rotating GC log
	// i.e: find /tmp/jvm-2023-10-28_09-07-59.log.9 from tmp/jvm-2023-10-28_09-07-59.log
	gcPathBefore := gcPath
	gcPath = findLatestFileInRotatingLogFiles(gcPathBefore)

	if gcPathBefore != gcPath {
		logger.Log("Found rotating logs: gcPath is updated from %s to %s", gcPathBefore, gcPath)
	}

	if len(dockerID) > 0 {
		err = DockerCopy(out, dockerID+":"+gcPath)
		if err == nil {
			gc, err = os.Open(out)
			return
		}
	} else {
		gc, err = os.Create(out)
		if err != nil {
			return
		}
		err = copyFile(gc, gcPath, pid)
		if err == nil {
			return
		}
	}

	// Attempt 2 to find the latest file in rotating gc logs
	logger.Log("collecting rotation gc logs, because file open failed %s", err.Error())

	// err is other than not exists
	if !os.IsNotExist(err) {
		return
	}

	// config.GlobalConfig.GCPath is not exists, maybe using -XX:+UseGCLogFileRotation
	d := filepath.Dir(gcPath)
	logName := filepath.Base(gcPath)
	var fs []string
	if len(dockerID) > 0 {
		output, err := DockerExecute(dockerID, "ls", "-1", d)
		if err != nil {
			return nil, err
		}
		scanner := bufio.NewScanner(bytes.NewReader(output))
		for scanner.Scan() {
			line := scanner.Text()
			line = strings.TrimSpace(line)
			fs = append(fs, line)
		}
	} else {
		open, err := os.Open(d)
		if err != nil {
			return nil, err
		}
		defer open.Close()
		fs, err = open.Readdirnames(0)
		if err != nil {
			return nil, err
		}
	}
	re := regexp.MustCompile(logName + "\\.([0-9]+?)\\.current")
	reo := regexp.MustCompile(logName + "\\.([0-9]+)")
	var rf []string
	files := make([]int, 0, len(fs))
	for _, f := range fs {
		r := re.FindStringSubmatch(f)
		if len(r) > 1 {
			rf = r
			continue
		}
		r = reo.FindStringSubmatch(f)
		if len(r) > 1 {
			p, err := strconv.Atoi(r[1])
			if err != nil {
				logger.Log("skipped file %s because can not parse its index", f)
				continue
			}
			files = append(files, p)
		}
	}
	if len(rf) < 2 {
		err = fmt.Errorf("can not find the current log file, %w", os.ErrNotExist)
		return
	}
	p, err := strconv.Atoi(rf[1])
	if err != nil {
		return
	}
	// try to find previous log
	var preLog string
	if len(files) == 1 {
		preLog = gcPath + "." + strconv.Itoa(files[0])
	} else if len(files) > 1 {
		files = append(files, p)
		sort.Ints(files)
		index := -1
		for i, file := range files {
			if file == p {
				index = i
				break
			}
		}
		if index >= 0 {
			if index-1 >= 0 {
				preLog = gcPath + "." + strconv.Itoa(files[index-1])
			} else {
				preLog = gcPath + "." + strconv.Itoa(files[len(files)-1])
			}
		}
	}
	if gc == nil {
		gc, err = os.Create(out)
		if err != nil {
			return
		}
	}
	if len(preLog) > 0 {
		logger.Log("collecting previous gc log %s", preLog)
		if len(dockerID) > 0 {
			tmp := filepath.Join(os.TempDir(), out+".pre")
			err = DockerCopy(tmp, dockerID+":"+preLog)
			if err == nil {
				err = copyFile(gc, tmp, pid)
			}
		} else {
			err = copyFile(gc, preLog, pid)
		}
		if err != nil {
			logger.Log("failed to collect previous gc log %s", err.Error())
		} else {
			logger.Log("collected previous gc log %s", preLog)
		}
	}

	curLog := filepath.Join(d, rf[0])
	logger.Log("collecting previous gc log %s", curLog)
	if len(dockerID) > 0 {
		tmp := filepath.Join(os.TempDir(), out+".cur")
		err = DockerCopy(tmp, dockerID+":"+curLog)
		if err == nil {
			err = copyFile(gc, tmp, pid)
		}
	} else {
		err = copyFile(gc, curLog, pid)
	}
	if err != nil {
		logger.Log("failed to collect previous gc log %s", err.Error())
	} else {
		logger.Log("collected previous gc log %s", curLog)
	}
	return
}

// combine previous gc log to new gc log
func copyFile(gc *os.File, file string, pid int) (err error) {
	log, err := os.Open(file)
	if err != nil && runtime.GOOS == "linux" {
		logger.Log("Failed to %s. Trying to open in the Docker container...", err)
		log, err = os.Open(filepath.Join("/proc", strconv.Itoa(pid), "root", file))
	}
	if err != nil {
		return
	}
	defer log.Close()
	_, err = io.Copy(gc, log)
	return
}

func fileExists(filename string) bool {
	info, err := os.Stat(filename)
	if os.IsNotExist(err) {
		return false
	}

	if info == nil {
		return false
	}

	return !info.IsDir()
}

func findLatestFileInRotatingLogFiles(gcPath string) string {
	pattern := gcPath + ".*"
	matches, err := doublestar.FilepathGlob(pattern, doublestar.WithFilesOnly(), doublestar.WithNoFollow())

	if fileExists(gcPath) {
		matches = append(matches, gcPath)
	}

	if err != nil {
		logger.Log("%s", err.Error())

		return gcPath
	}

	var latest os.FileInfo

	for _, match := range matches {
		fileInfo, err := os.Lstat(match)
		if err != nil {
			// The JVM can rotate a file away between the glob and this read.
			logger.Log("%s", err.Error())

			continue
		}

		// The JVM creates its new file in the same clock tick it renames the old one,
		// so on equal times the name it always writes to wins.
		if latest == nil || fileInfo.ModTime().After(latest.ModTime()) ||
			(fileInfo.ModTime().Equal(latest.ModTime()) && isCurrentGCLog(gcPath, match)) {
			latest = fileInfo
		}
	}

	if latest != nil {
		gcPath = filepath.Join(filepath.Dir(gcPath), latest.Name())
	}

	return gcPath
}

// isCurrentGCLog reports whether path is a name the JVM always writes to: the base
// file of a rotating log, or the .current file of the JDK 8 rotation.
func isCurrentGCLog(gcPath, path string) bool {
	return path == gcPath || strings.HasSuffix(path, ".current")
}
