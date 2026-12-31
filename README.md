# yc-360 Collector: One Script to Capture 360° Production Artifacts
[![License](https://img.shields.io/badge/license-Apache%202.0-orange.svg)](LICENSE)
[![Docs](https://img.shields.io/badge/yc--360%20Script-Documentation-green)](https://docs.ycrash.io/yc-360/launch-modes/only-capture-mode.html)

![img](/docs/images/360-degree.png)

## What is yc-360 Collector?

**yc-360 Collector** is a simple script that captures 16 different artifacts from your application in a [pristine manner](https://docs.ycrash.io/yc-360/features/pristine-capture.html), which are highly useful to troubleshoot production problems. Here is the list of artifacts captured by the script:

| **Artifact**           | **Why It’s Important**  |
| ---------------------- | ------------------------|
| **Application Log**    | The primary troubleshooting artifact. It helps you identify exceptions, timeouts, performance degradations, and business logic errors that directly explain application malfunctions. |
| **GC Log**             | Records garbage collection activity and helps you identify frequent collections, long pauses, and memory overuse that degrade application throughput and latency. |
| **Thread Dump**        | Captures a snapshot of all JVM threads and helps you identify deadlocks, BLOCKED threads, threads stuck on external calls, or runaway CPU-consuming threads. |
| **Heap Dump**          | Provides a complete memory snapshot of the JVM and helps you identify memory leaks, objects retaining excessive references, and inefficient data structures. |
| **Heap Substitute**    | Offers a lightweight version of heap details when full heap dumps are restricted or too large. Helps you understand object growth and memory allocation patterns. |
| **top**                | Displays system-wide CPU and memory utilization and helps you identify whether system resources are saturated. It also reveals if other processes are consuming CPU or memory and whether CPU cycles are stolen by the kernel or hypervisor. |
| **ps**                 | Lists all running processes and helps you identify zombie, orphaned, or unexpected processes that consume resources or interfere with application performance.  |
| **top -H**             | Shows CPU usage at the thread level and helps you pinpoint which thread within the JVM or another process is consuming excessive CPU time. |
| **Disk Usage (df -h)** | Displays available and used disk space and helps you identify low-disk or full-disk conditions that can lead to logging failures, crashes, or corrupted writes.|
| **dmesg**              | Shows kernel-level system messages and helps you identify hardware issues, driver failures, Out-of-Memory (OOM) kills, and kernel panics affecting system stability. |
| **netstat**            | Lists active network connections, open ports, and listening sockets and helps you identify stuck connections, port conflicts, or network floods. |
| **ping**               | Measures network reachability and latency to remote endpoints and helps you identify network disconnections, packet loss, or routing delays. |
| **vmstat**             | Reports virtual memory, I/O, and CPU scheduling metrics and helps you identify paging, swapping, CPU run queue build-up, blocked processes, and I/O waits. |
| **iostat**             | Displays disk I/O throughput, utilization, and latency statistics and helps you identify slow or overloaded disks that contribute to high response times or bottlenecks.|
| **Kernel Parameters**  | Lists important OS tuning parameters and helps you identify misconfigurations such as low file descriptor limits, restricted socket buffers, or suboptimal memory settings. |
| **Extended Data**      | Captures any additional scripts or diagnostic data you configure. Helps you include application-specific, framework-specific, or environment-specific metrics for deeper analysis. |
| **Metadata**           | Collects system and JVM details such as hostname, OS version, uptime, and JVM version, helping you correlate incidents across environments or reproduce problems accurately. |



## Why you need yc-360 Collector?

**1. Capture Deeper 360° Artifacts for Root Cause Analysis:** Monitoring tools like APMs are excellent at reporting problems such as memory spikes, high CPU usage, or degraded response times. However, when it's time to get to the root cause, you need more than charts and alerts. For example, if memory consumption spikes, you will need a heap dump to identify which objects are leaking. If CPU usage increases, a thread dump is required to trace it back to the exact lines of code causing the spike. The yc-360 script complements your APM by collecting these [deeper diagnostic artifacts](https://www.youtube.com/watch?v=SjqMp8yE9sE) in a single run—making it much easier and faster to isolate the problem.

**2. Accelerate Troubleshooting in Customer On-Prem Environments:** In many cases, our application runs on a customer’s infrastructure where we don’t have shell access or real-time visibility. Asking them to send screenshots or partial logs [rarely provides enough context to troubleshoot effectively](https://blog.ycrash.io/key-challenges-in-troubleshooting-applications-at-customer-premise/). The yc-360 script solves this by giving you a simple script that the customer can run themselves. It gathers all the essential artifacts across Application, JVM, system, and network layers - so you get everything you need to troubleshoot the issue thoroughly, even without direct access.

**3. Forecast Production Incidents During Pre-Release Testing:** Before every release, we run performance tests to validate CPU, memory, and response times. But these Macro-Metrics alone don’t reveal deeper risks. yc-360 script enables you to analyze Micro-Metrics like GC throughput, object allocation rate, socket usage, and thread pool behaviors. These overlooked Micro-metrics, signals early signs of instability, giving you a chance to [identify the performance issues before they hit production](https://blog.ycrash.io/micro-metrics-every-performance-engineer-should-validate-before-sign-off/).

## Getting Started - How to run the yc-360 Collector?

It's easy to get started with the yc-360 Collector. Just follow the simple steps given below. In a matter of seconds, you’ll be able to trigger the script and collect all the critical artifacts needed for troubleshooting.

<details>
	<summary><strong>Linux</strong></summary></br>
	
<strong>1. Create a directory for yc-360 Collector </strong>
```sh
mkdir -p /opt/workspace/yc-360
cd /opt/workspace/yc-360
```
<strong>2. Download the latest yc-360 Collector</strong>

```sh
wget https://tier1app.com/dist/ycrash/yc-360-latest.zip
```

<strong>3. Extract the downloaded zip file </strong>

```sh
unzip yc-360-latest.zip
```
<strong>4.</strong> After unzipping, navigate to the <strong>linux</strong> directory. Inside this directory, select the yc-360 script that matches your server's architecture (`amd64` or `arm64`).

<strong>5. Execute yc-360 Collector:</strong> Run the script with your target application's process ID:

When you execute the below command, the yc-360 script will capture all the artifacts/logs from the target JVM & host for analysis. Captured artifacts will be packed into a zstd-compressed tar file and stored in the directory where the above command was executed. The file will have the name in the format: 'yc-YYYY-MM-DDTHH-mm-ss.zst'. **Example**: 'yc-2024-09-23T14-02-42.zst'. To extract it, run `tar -xf yc-2024-09-23T14-02-42.zst` (this needs the `zstd` package).

<strong>For Java applications:</strong>

```sh
./yc -onlyCapture -p {PID} -j {JAVA_HOME} -a {APPLICATION_NAME}
```

<strong>For Node.js applications:</strong>

Before running the script, make sure your Node.js application has the yCrash hook loaded. This is a one time setup step on the application side, separate from running yc-360 itself. See [Node.js Diagnostic Capture](https://docs.ycrash.io/yc-360/features/nodejs-diagnostic-capture.html#hook-mode) for how to configure it.

```sh
./yc -onlyCapture -p {PID} -appRuntime=nodejs -a {APPLICATION_NAME}
```

<strong>INFO:</strong>

+ `{PID}`: This is the process ID of your Java application. Not sure how to find process Id? [Learn here](https://docs.ycrash.io/yc-360/faq/identifying-process.html). Alternatively, you can pass Unique Token that will uniquely identify the process in container. [What is Unique Token?](https://docs.ycrash.io/yc-360/faq/what-is-unique-token-in-process.html)

+ `{JAVA_HOME}`: The directory path where Java is installed in your environment.

+ `{APPLICATION_NAME}`: Friendly name for the application (displayed in the yCrash dashboard).

<strong>IMPORTANT TIP:</strong>

<strong>For Java applications:</strong>

+ The yc-360 script must be executed with the **same user privileges as the Java application**. For example, if the application runs under the `tomcat-user` user, yc-360 script must also be executed by `tomcat-user` user.

+ To detect memory-related issues, **GC logging** must be enabled for your application. You can enable GC logging by using the JVM arguments listed [here](https://docs.ycrash.io/yc-360/faq/how-to-enable-gc-logs.html).

+ The yc-360 script doesn't capture heap dump by default. Pass `-hd` argument to capture heap dump. For more information, please visit [How to Capture Heap Dump?](https://docs.ycrash.io/yc-360/faq/how-to-capture-heapdump.html)

--------

<strong>For Node.js applications:</strong>

+ The yc-360 script must be executed with the same user privileges as the Node.js application.

+ The yCrash hook must already be loaded in the target process before the script runs. It can't attach to an application after the fact. See [Node.js Diagnostic Capture](https://docs.ycrash.io/yc-360/features/nodejs-diagnostic-capture.html#hook-mode) for setup.

+ GC Log auto discovery works out of the box on Linux, as long as the application was started with `--trace-gc`.

</details>

<details>
	<summary><strong>MacOS</strong></summary></br>
	
<strong>1. Create a directory for yc-360 script </strong>
```sh
mkdir -p /opt/workspace/yc-360
cd /opt/workspace/yc-360
```
<strong>2. Download the latest yc-360 script</strong>

```sh
wget https://tier1app.com/dist/ycrash/yc-360-latest.zip
```

<strong>3. Extract the downloaded zip file </strong>

```sh
unzip yc-360-latest.zip
```
<strong>4.</strong> After unzipping, navigate to the <strong>mac</strong> directory. Inside this directory, select the yc-360 script that matches your server's architecture (`amd64` or `arm64`).

<strong>5. Execute yc-360 Collector:</strong> Run the script with your target application's process ID:

When you execute the below command, the yc-360 script will capture all the artifacts/logs from the target JVM & host for analysis. Captured artifacts will be packed into a zstd-compressed tar file and stored in the directory where the above command was executed. The file will have the name in the format: 'yc-YYYY-MM-DDTHH-mm-ss.zst'. **Example**: 'yc-2024-09-23T14-02-42.zst'. To extract it, run `tar -xf yc-2024-09-23T14-02-42.zst`.

<strong>For Java applications:</strong>

```sh
./yc -onlyCapture -p {PID} -j {JAVA_HOME} -a {APPLICATION_NAME}
```

<strong>For Node.js applications:</strong>

Before running the script, make sure your Node.js application has the yCrash hook loaded. This is a one time setup step on the application side, separate from running yc-360 itself. See [Node.js Diagnostic Capture](https://docs.ycrash.io/yc-360/features/nodejs-diagnostic-capture.html#hook-mode) for how to configure it.

```sh
./yc -onlyCapture -p {PID} -appRuntime=nodejs -a {APPLICATION_NAME}
```

<strong>INFO:</strong>

+ `{PID}`: This is the process ID of your Java application. Not sure how to find process Id? [Learn here](https://docs.ycrash.io/yc-360/faq/identifying-process.html). Alternatively, you can pass Unique Token that will uniquely identify the process in container. [What is Unique Token?](https://docs.ycrash.io/yc-360/faq/what-is-unique-token-in-process.html)

+ `{JAVA_HOME}`: The directory path where Java is installed in your environment.

+ `{APPLICATION_NAME}`: Friendly name for the application (displayed in the yCrash dashboard).

<strong>IMPORTANT TIP:</strong>

<strong>For Java applications:</strong>

+ The yc-360 script must be executed with the **same user privileges as the Java application**. For example, if the application runs under the `tomcat-user` user, yc-360 script must also be executed by `tomcat-user` user.

+ To detect memory-related issues, **GC logging** must be enabled for your application. You can enable GC logging by using the JVM arguments listed [here](https://docs.ycrash.io/yc-360/faq/how-to-enable-gc-logs.html).

+ The yc-360 script doesn't capture heap dump by default. Pass `-hd` argument to capture heap dump. For more information, please visit [How to Capture Heap Dump?](https://docs.ycrash.io/yc-360/faq/how-to-capture-heapdump.html)

-------

<strong>For Node.js applications:</strong>

+ The yc-360 script must be executed with the same user privileges as the Node.js application.

+ The yCrash hook must already be loaded in the target process before the script runs. It can't attach to an application after the fact. See [Node.js Diagnostic Capture](https://docs.ycrash.io/yc-360/features/nodejs-diagnostic-capture.html#hook-mode)for setup.

+ GC Log auto discovery works out of the box on macOS, as long as the application was started with `--trace-gc`.

</details>

<details>
	<summary><strong>Windows</strong></summary></br>
	
<strong>1. Download:</strong> Download the latest version of the yc-360 script from [here](https://tier1app.com/dist/ycrash/yc-360-latest.zip).

<strong>2. Extract:</strong> Unzip the package and navigate to the windows directory:

```
cd windows
```

<strong>3. Execute yc-360 Collector:</strong> Run the script with your target application's process ID:

When the command is executed, the yc-360 script captures all artifacts from the target application and host. The collected artifacts are packed into a zstd-compressed tar file and saved in the directory where the command was executed. The file is named in the format: **`yc-YYYY-MM-DDTHH-mm-ss.zst`**. For example: **`yc-2024-09-23T14-02-42.zst`**.

**For Java applications:**

```shell
.\yc -onlyCapture -p {PID} -j {JAVA_HOME} -a {APPLICATION_NAME}
```

**For .NET applications:**

```shell
.\yc -onlyCapture -appRuntime=dotnet -p {PID}
```

<strong>For Node.js applications:</strong>

Before running the script, make sure your Node.js application has the yCrash hook loaded. This is a one time setup step on the application side, separate from running yc-360 itself. See [Node.js Diagnostic Capture](https://docs.ycrash.io/yc-360/features/nodejs-diagnostic-capture.html#hook-mode) for how to configure it.

```shell
.\yc -onlyCapture -p {PID} -appRuntime=nodejs -a {APPLICATION_NAME}
```

<strong>INFO:</strong>

+ `{PID}`: The process ID of your target application. Not sure how to find the process ID? [Learn here](https://docs.ycrash.io/yc-360/faq/identifying-process.html). Alternatively, you can pass a Unique Token to uniquely identify the process in a container. [What is Unique Token?](https://docs.ycrash.io/yc-360/faq/what-is-unique-token-in-process.html)

+ `{JAVA_HOME}`: The directory path where Java is installed in your environment. The **`j`** argument is required for Java applications only. Not applicable for .NET applications.

+ `{APPLICATION_NAME}`: Friendly name for the application (displayed in the yCrash dashboard).

<strong>IMPORTANT TIP:</strong>

**For Java applications:**

+ The yc-360 script must be executed with the **same user privileges as the Java application**. For example, if the application runs under the `tomcat-user` user, yc-360 script must also be executed by `tomcat-user` user.

+ To detect memory-related issues, **GC logging** must be enabled for your application. You can enable GC logging by using the JVM arguments listed [here](https://docs.ycrash.io/yc-360/faq/how-to-enable-gc-logs.html).

+ The yc-360 script doesn't capture heap dump by default. Pass `-hd` argument to capture heap dump. For more information, please visit [How to Capture Heap Dump?](https://docs.ycrash.io/yc-360/faq/how-to-capture-heapdump.html)

--------

**For .NET applications:**

+ Ensure **Event Tracing for Windows (ETW)** is enabled in your environment. It is required to capture .NET artifacts.

+ The yc-360 script must be run with **administrator permissions** to capture .NET artifacts.

+ Heap dumps are not captured for .NET applications. Instead, the script captures **lightweight heap substitute data** for memory analysis.

The yc-360 script auto-detects the target runtime by default. If you need to override the detected runtime for a .NET app, append **`-appRuntime dotnet`** to the command.

**For Example:**
```shell
.\yc -onlyCapture -p {PID} -appRuntime dotnet
```
Replace {PID} with the process ID of your .NET application.

--------
**For Node.js applications:

+ The yCrash hook must already be loaded in the target process before the script runs. It can't attach to an application after the fact. See [Node.js Diagnostic Capture](https://docs.ycrash.io/yc-360/features/nodejs-diagnostic-capture.html#hook-mode) for setup.

+ GC Log capture on Windows requires `-nodejsGCLogPath` pointing at your application's redirected output file. There's no auto discovery on this platform. See [`nodejsGCLogPath`](https://docs.ycrash.io/yc-360/arguments-description/nodejsGCLogPath.html).
</details>

<details>
	<summary><strong>Docker</strong></summary></br>

You can run the yc-360 script in a Docker environment using one of the following approaches, depending on your deployment setup and monitoring preferences:

1. [Run yc-360 Collector in Sidecar Container](https://docs.ycrash.io/yc-360/docker-container/deployment-options/run-yc-360-script-as-sidecar-container.html) – Run the script in a separate container alongside your application container.

2. [Run yc-360 Collector in Same Container](https://docs.ycrash.io/yc-360/docker-container/deployment-options/run-yc-360-script-in-same-container.html) – Embed the yc-360 script directly inside the application container.

3. [Run yc-360 Collector on Host](https://docs.ycrash.io/yc-360/docker-container/deployment-options/run-yc-360-script-on-host.html) – Run the script on the host that is running your Docker containers.

**For Node.js applications**, set `NODE_OPTIONS` as an environment variable on your application's container before you start it. See [Node.js Diagnostic Capture](https://docs.ycrash.io/yc-360/features/nodejs-diagnostic-capture.html#hook-mode) for the full setup, including how to point both sides at a shared runtime directory in a containerized deployment.

</details>

<details>
	<summary><strong>Kubernetes</strong></summary></br>
	
You can run the yc-360 Collector in a Kubernetes environment using one of the following approaches, depending on your deployment setup and monitoring preferences:

1. [Run yc-360 Collector in Sidecar Container](https://docs.ycrash.io/yc-360/kubernetes/deployment-options/run-as-sidecar-container.html) – Add yc-360 as a separate container in your pod spec.

2. [Run yc-360 Collector in Same Container](https://docs.ycrash.io/yc-360/kubernetes/deployment-options/run-in-same-container.html) – Install and run the script directly inside your application container.

**For Node.js applications**, set `NODE_OPTIONS` in your pod's container `env` spec before the pod starts. See [Node.js Diagnostic Capture](https://docs.ycrash.io/yc-360/features/nodejs-diagnostic-capture.html#hook-mode) for the full setup.
</details>

<details>
	<summary><strong>OpenShift</strong></summary></br>
	
To monitor applications running in OpenShift, deploy the yc-360 Collector using:

[Run yc-360 Collector in Sidecar Container](https://docs.ycrash.io/yc-360/openshift/deployment-options/run-as-sidecar-container.html)– Add yc-360 alongside your application within the pod template.

**For Node.js applications**, set `NODE_OPTIONS` in your pod's container `env` spec before the pod starts. See [Node.js Diagnostic Capture](https://docs.ycrash.io/yc-360/features/nodejs-diagnostic-capture.html#hook-mode) for the full setup.
</details>

<details>
	<summary><strong>AWS Fargate</strong></summary></br>
	
You can run the yc-360 Collector in an AWS Fargate environment using one of the following approaches, depending on your orchestration platform:

<strong>Fargate on ECS:</strong>

[Run yc-360 Collector in Sidecar Container for ECS Fargate](https://docs.ycrash.io/yc-360/aws-fargate/deployment-options/run-as-sidecar-container-ecs.html) – Add yc-360 as a sidecar container in your ECS task definition to automatically capture metrics and logs from your application container.

**For Node.js applications**, set `NODE_OPTIONS` on your application's container definition before it starts. See [Node.js Diagnostic Capture](https://docs.ycrash.io/yc-360/features/nodejs-diagnostic-capture.html#hook-mode) for the full setup.
</details>

<details>
	<summary><strong>PostgreSQL database</strong></summary></br>

The yc-360 script can also capture a PostgreSQL database: its sessions and locks, health, slow queries and settings, and on the database host its server log and host artifacts. A `db:` block in a configuration file of its own makes the run a database capture, with no process ID; its `engine:` names the database's kind:

```yaml
options:
  db:
    - id: orders-primary
      engine: postgres
      host: db.internal
      database: orders_db
      username: yc_monitor
      password: ${YC_ORDERS_DB_PASSWORD}
      captureDuration: 2m
      frequency: 30s
```

The file must be readable by its owner alone (`chmod 600 db.yaml`). Then run one of:

```sh
./yc -c db.yaml -onlyCapture               # capture and save the bundle locally
./yc -c db.yaml -s <server> -k <key>       # capture and upload
./yc -c db.yaml -m3 -s <server> -k <key>   # monitor the database: a sample every minute
```

See [PostgreSQL capture](docs/postgres-capture.md) for every setting, the role to grant, what leaves the database and where to run the script.
</details>

## How to Analyze the Artifacts Generated by the yc-360-Collector?

You can analyze the artifacts captured by yc-360-Collector either manually or through [yCrash server](https://ycrash.io/). yCrash server analyzes all the captured data and generates a root cause analysis report instantly. You can use the [Bundle upload](https://docs.ycrash.io/ycrash-features/bundle-upload.html#step-1-go-to-upload-incident-form) feature in the yCrash server to analyze the captured 360-degree data. 

## FAQ

<details>
  <summary><strong>1. What if I Want to Capture Additional Data that yc-360 Collector Doesn’t Collect by Default?</strong></summary></br>
  
You can extend the functionality using the [`-edScript` argument](https://docs.ycrash.io/yc-360/features/extended-data.html). This lets you specify a custom script that yc-360 script will execute as the final step, allowing you to capture additional logs, metrics, or custom files specific to your environment.
</details>

<details>
  <summary><strong>2. What is the Overhead of Running yc-360 Collector?</strong></summary></br>

The yc-360 Collector is designed to be lightweight and non-intrusive, ensuring minimal impact on your application's performance. It primarily reads existing system and application data without altering configurations or consuming significant resources. In performance tests conducted on a Linux machine running a Java Spring Boot application, the script demonstrated:

- **CPU Usage:** Averaging around 0.05%, with occasional spikes up to 3% during data collection.
- **Memory Usage:** Consistently between 0.1% and 0.2%.

These metrics indicate that yc-360 Collector can safely run in production environments without causing noticeable overhead. For detailed insights, refer to the [yc-360 Collector Overhead Performance](https://blog.ycrash.io/ycrash-agent-overhead-performance/) blog post.
</details>

<details>
  <summary><strong>3. Is it Safe to Run yc-360 Collector in Production Environments?</strong></summary></br>

Absolutely. The yc-360 Collector is a non-intrusive, Collector. It doesn’t modify any application or system configuration. It only reads and collects diagnostics and is safe to run even in high-availability production environments.
</details>

<details>
  <summary><strong>4. Can yc-360 Collector be executed in containerized environments like Docker, Kubernetes, or OpenShift?</strong></summary></br>

Yes, yc-360 Collector is designed to work seamlessly across all major environments — including bare-metal servers, virtual machines, Docker containers, Kubernetes, and OpenShift. You can execute the script directly inside your containers or use it as part of a sidecar or init container to collect diagnostic data. For detailed guidance on each supported environments, visit [https://docs.ycrash.io/yc-360/environment/introduction.html](https://docs.ycrash.io/yc-360/environment/introduction.html)
</details>

<details>
  <summary><strong>5. What if I don’t have Direct Access to the Production Environment?</strong></summary></br>

That’s exactly what yc-360 Collector is built for. You can send the script to your customer or operations team and ask them to run it on your behalf. It generates a ZIP file with all the artifacts, which they can send back to you for analysis.
</details>

<details>
  <summary><strong>6. How Much Time Does it Take to Run?</strong></summary></br>

In most environments, yc-360 Collector completes execution in under 30 seconds. However, collecting heap dumps may take longer depending on the heap size and system performance.
</details>

<details>
  <summary><strong>7. What Kind of Issues Can yc-360 Collector Help Troubleshoot?</strong></summary></br>

The yc-360 Collector is effective in diagnosing memory leaks, GC pauses, CPU spikes, thread contention, application freezes, disk pressure, network latency, backend slowness, and more. It provides a 360° snapshot of your application and environment at the time of the issue.
</details>

<details>
  <summary><strong>8. Where can I analyze the artifacts generated by the yc-360 Collector?</strong></summary></br>

You have two options:

- **Manual Analysis**: You can analyze individual artifacts using specialized tools like [gceasy.io](https://gceasy.io) for GC logs, [fastThread.io](https://fastthread.io) for thread dumps, [heaphero.io](https://heaphero.io) for heap dumps, or Eclipse MAT.

- **Automated Unified Analysis**: You can upload the entire artifact bundle to yCrash.io using the Bundle Upload feature for a comprehensive 360° root cause analysis.
For more details, refer to the [Bundle Upload](https://docs.ycrash.io/ycrash-features/bundle-upload.html) documentation.
</details>

<details>
  <summary><strong>9. How do I Schedule yc-360 Collector to Run Periodically?</strong></summary></br>

You can schedule the script using cron (Linux/macOS), Task Scheduler (Windows), or Kubernetes CronJobs (in container environments). Just ensure the appropriate execution permission is set for the yc-360 script and Read/Write permissions for the output directory.
</details>

<details>
  <summary><strong>10. Is yc-360 Collector Customizable?</strong></summary></br>

Yes. The yc-360 Collector is designed as a modular shell script. You can clone the repository and customize individual collection commands or add/remove specific artifacts based on your organization’s requirements.
</details>

<details>
  <summary><strong>11. Is Support Available for yc-360 Collector?</strong></summary></br>

For community support, please use the [GitHub Issues page](https://github.com/ycrash/yc-data-script/issues). For enterprise-grade support and integration assistance, visit [yCrash.io](https://ycrash.io/).
</details>

<details>
  <summary><strong>12. How to Build the yc-360-Collector?</strong></summary></br>

Please refer to any one of the following links if you want to build the yc-360-Collector in that corresponding operating system:

1. Build yc-360-Collector in [Linux](/docs/build/build_yc_360_script_linux.md)
2. Build yc-360-Collector in [MacOS](/docs/build/build_yc_360_script_macos.md)
3. Build yc-360-Collector in [Windows](/docs/build/build_yc_360_script_windows.md)

</details>
