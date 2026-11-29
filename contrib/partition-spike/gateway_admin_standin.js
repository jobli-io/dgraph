// A stand-in for the part of the gateway's admin API that lambda calls (spike).
//
// Lambda registers an application as an OAuth client with the gateway (Tyk's admin API:
// /tyk/oauth/clients/...), and reads a client's secret back from it. That API is reachable
// only from inside the cluster the gateway runs in, so a lambda on a developer's machine
// has nothing to call and refuses the mutation ("Internal server gateway configuration
// missing"). This answers those calls the way Tyk does, keeping the clients in memory.
//
// It is not the gateway: a client registered here cannot sign in to the real one.
const http = require("http");

const KEY = process.env.ADMIN_KEY || "spike";
const clients = new Map();

function send(res, status, body) {
    const raw = JSON.stringify(body);
    res.writeHead(status, { "Content-Type": "application/json", "Content-Length": Buffer.byteLength(raw) });
    res.end(raw);
}

http.createServer((req, res) => {
    let raw = "";
    req.on("data", (c) => (raw += c));
    req.on("end", () => {
        const path = new URL(req.url, "http://x").pathname.replace(/\/+$/, "");
        if (path === "" || path === "/hello") return send(res, 200, { status: "pass", clients: clients.size });
        if (req.headers["x-tyk-authorization"] !== KEY) {
            return send(res, 403, { status: "error", message: "Attempted administrative access with invalid or missing key!" });
        }
        let body = {};
        try {
            body = raw ? JSON.parse(raw) : {};
        } catch (e) {
            return send(res, 400, { status: "error", message: "Unmarshalling failed" });
        }
        if (req.method === "POST" && path === "/tyk/oauth/clients/create") {
            if (!body.client_id) return send(res, 400, { status: "error", message: "client_id is required" });
            clients.set(body.client_id, { meta_data: {}, ...body });
            return send(res, 200, clients.get(body.client_id));
        }
        const one = /^\/tyk\/oauth\/clients\/([^/]+)\/([^/]+)$/.exec(path);
        if (one) {
            const id = decodeURIComponent(one[2]);
            const known = clients.get(id);
            if (req.method === "GET") {
                return known ? send(res, 200, known) : send(res, 404, { status: "error", message: "OAuth Client ID not found" });
            }
            if (req.method === "PUT") {
                if (!known) return send(res, 404, { status: "error", message: "OAuth Client ID not found" });
                clients.set(id, { ...known, ...body, secret: known.secret });
                return send(res, 200, clients.get(id));
            }
            if (req.method === "DELETE") {
                if (!known) return send(res, 404, { status: "error", message: "OAuth Client ID not found" });
                clients.delete(id);
                return send(res, 200, { key: id, status: "ok", action: "deleted" });
            }
        }
        const list = /^\/tyk\/oauth\/clients\/([^/]+)$/.exec(path);
        if (list && req.method === "GET") return send(res, 200, [...clients.values()]);
        // anything else of the admin or the proxy's own API: accepted, with nothing to say
        return send(res, 200, {});
    });
}).listen(8080, () => console.log("gateway admin stand-in on 8080"));
