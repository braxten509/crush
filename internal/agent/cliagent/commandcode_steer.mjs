// Crush's Command Code mod: hands messages the user queues mid-turn to the
// running turn. Command Code's ACP server refuses a second session/prompt
// while one runs, but its agent loop reads queued steering messages after
// every tool call (and before it would stop), and mods may queue them.
//
// Crush listens on the Unix socket named in CRUSH_COMMANDCODE_STEER and
// writes one JSON line per message: {"id": 1, "text": "..."}. The mod
// answers {"ready": true} once connected and {"taken": 1} when the loop
// takes a message in. Without the variable the mod does nothing.
import net from "node:net";

export default function crushSteer(cmd) {
  const path = process.env.CRUSH_COMMANDCODE_STEER;
  if (!path) return;
  const sock = net.createConnection(path);
  sock.unref();
  sock.setEncoding("utf8");
  sock.on("error", () => {});
  const send = (msg) => {
    if (!sock.destroyed) sock.write(JSON.stringify(msg) + "\n");
  };
  let buf = "";
  sock.on("data", (chunk) => {
    buf += chunk;
    for (let i = buf.indexOf("\n"); i >= 0; i = buf.indexOf("\n")) {
      const line = buf.slice(0, i);
      buf = buf.slice(i + 1);
      let msg;
      try {
        msg = JSON.parse(line);
      } catch {
        continue;
      }
      if (!msg || typeof msg.text !== "string") continue;
      const id = msg.id;
      cmd.queueMessage({
        content: msg.text,
        deliverAs: "steer",
        onDrained: () => {
          send({ taken: id });
        },
      });
    }
  });
  sock.on("connect", () => send({ ready: true }));
}
