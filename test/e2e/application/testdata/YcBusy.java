import java.util.ArrayList;
import java.util.List;

// YcBusy allocates steadily on four threads, so that its GC log has events and its
// thread dumps have threads to show.
public class YcBusy {
    public static void main(String[] args) throws Exception {
        for (int i = 0; i < 3; i++) {
            Thread worker = new Thread(YcBusy::churn, "yc-worker-" + i);
            worker.setDaemon(true);
            worker.start();
        }
        churn();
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
