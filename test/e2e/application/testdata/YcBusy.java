import java.io.FileWriter;
import java.io.PrintWriter;
import java.util.ArrayList;
import java.util.List;

// YcBusy allocates steadily on four threads, so that its GC log has events and its
// thread dumps have threads to show. It prints a line once they run, which the tests
// wait for before attaching. With log=<path> it also keeps that file open and writes a
// line to it every second, as an application's log.
public class YcBusy {
    static final String READY = "YcBusy ready";

    public static void main(String[] args) throws Exception {
        PrintWriter log = null;
        for (String arg : args) {
            if (arg.startsWith("log=")) {
                log = new PrintWriter(new FileWriter(arg.substring("log=".length()), true), true);
            }
        }

        for (int i = 0; i < 3; i++) {
            Thread worker = new Thread(YcBusy::churn, "yc-worker-" + i);
            worker.setDaemon(true);
            worker.start();
        }

        if (log != null) {
            final PrintWriter out = log;
            Thread writer = new Thread(() -> writeLog(out), "yc-log-writer");
            writer.setDaemon(true);
            writer.start();
        }

        System.out.println(READY);
        System.out.flush();
        churn();
    }

    static void writeLog(PrintWriter log) {
        for (long n = 1; ; n++) {
            log.println("YcBusy log line " + n);
            try {
                Thread.sleep(1000);
            } catch (InterruptedException e) {
                return;
            }
        }
    }

    static void churn() {
        List<byte[]> keep = new ArrayList<>();
        while (true) {
            keep.add(new byte[64 * 1024]);
            if (keep.size() > 400) {
                keep.clear();
            }
            try {
                Thread.sleep(5);
            } catch (InterruptedException e) {
                return;
            }
        }
    }
}
