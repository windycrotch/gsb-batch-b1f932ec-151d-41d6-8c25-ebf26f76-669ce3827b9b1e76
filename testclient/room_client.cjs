/*
 * Independent acceptance client built on the OFFICIAL socket.io-client v2
 * (the protocol generation matching go-socket.io v1.4.4: Socket.IO v2 /
 * Engine.IO v3). It drives the real roomserver over genuine socket.io
 * connections and prints observable lifecycle/performance results.
 *
 * Usage:
 *   node room_client.cjs --scenario reconnect [--server http://127.0.0.1:8080]
 *   node room_client.cjs --scenario load --clients 200
 *   node room_client.cjs --scenario cycles --cycles 500
 */

const io = require('socket.io-client');

function parseArgs(argv) {
  const args = {
    server: 'http://127.0.0.1:8080',
    nsp: '/game',
    room: 'demo-room',
    player: 'demo-player',
    scenario: 'reconnect',
    clients: 200,
    cycles: 500,
  };

  for (let i = 2; i < argv.length; i++) {
    const key = argv[i];
    const value = argv[i + 1];

    if (key === '--server') args.server = value;
    else if (key === '--nsp') args.nsp = value;
    else if (key === '--room') args.room = value;
    else if (key === '--player') args.player = value;
    else if (key === '--scenario') args.scenario = value;
    else if (key === '--clients') { args.clients = Number(value); i++; }
    else if (key === '--cycles') { args.cycles = Number(value); i++; }
    else if (key.startsWith('--')) {
      // boolean-ish flag ignored
    }
  }

  return args;
}

function connect(args) {
  const namespaceURL = args.server.replace(/\/$/, '') + args.nsp;

  return new Promise((resolve, reject) => {
    const socket = io(namespaceURL, {
      path: '/socket.io',
      transports: ['websocket'],
      forceNew: true,
      reconnection: false,
      timeout: 10000,
    });

    const timer = setTimeout(() => {
      socket.close();
      reject(new Error('socket connect timeout'));
    }, 15000);

    socket.on('connect', () => {
      clearTimeout(timer);
      resolve(socket);
    });

    socket.on('connect_error', (err) => {
      clearTimeout(timer);
      socket.close();
      reject(err);
    });
  });
}

// The gateway handlers speak the fab.io convention: one JSON-string argument
// and a JSON-string acknowledgement envelope.
function emitAck(socket, event, payload, timeoutMs = 15000) {
  return new Promise((resolve, reject) => {
    const timer = setTimeout(() => reject(new Error(`ack timeout for ${event}`)), timeoutMs);

    socket.emit(event, JSON.stringify(payload), (raw) => {
      clearTimeout(timer);

      let envelope;
      try {
        envelope = JSON.parse(raw);
      } catch (err) {
        reject(new Error(`bad ack JSON: ${raw}`));
        return;
      }

      resolve(envelope);
    });
  });
}

function percentile(samples, p) {
  if (samples.length === 0) return 0;
  const sorted = [...samples].sort((a, b) => a - b);
  const rank = Math.ceil((p / 100) * sorted.length);
  return sorted[Math.min(sorted.length, Math.max(1, rank)) - 1];
}

function reportLatencies(label, samples) {
  console.log(
    `${label} n=${samples.length} p50=${percentile(samples, 50).toFixed(2)}ms ` +
      `p95=${percentile(samples, 95).toFixed(2)}ms p99=${percentile(samples, 99).toFixed(2)}ms ` +
      `max=${Math.max(...samples).toFixed(2)}ms`
  );
}

async function scenarioJoin(args) {
  const socket = await connect(args);

  const join = await emitAck(socket, 'RoomJoin', { roomId: args.room, playerId: args.player });
  console.log('join envelope:', JSON.stringify(join));

  const query = await emitAck(socket, 'RoomQuery', { roomId: args.room });
  console.log('query envelope:', JSON.stringify(query).slice(0, 800));

  socket.close();
}

async function scenarioReconnect(args) {
  const a = await connect(args);
  const joinA = await emitAck(a, 'RoomJoin', { roomId: args.room, playerId: args.player });
  console.log(`[A] id=${a.id} join status=${joinA.status}`);

  const b = await connect(args);
  const joinB = await emitAck(b, 'RoomJoin', { roomId: args.room, playerId: args.player });
  console.log(`[B] id=${b.id} join status=${joinB.status} (same player reconnect)`);

  const stale = await emitAck(a, 'RoomMessage', {
    roomId: args.room, event: 'move', data: { old: true },
  });
  console.log(`[A->server] old connection message => status=${stale.status} error=${JSON.stringify(stale.error)}`);

  const valid = await emitAck(b, 'RoomMessage', {
    roomId: args.room, event: 'move', data: { new: true },
  });
  console.log(`[B->server] current connection message => status=${valid.status}`);

  const query = await emitAck(b, 'RoomQuery', { roomId: args.room });
  const body = query.response;
  const room = body && body.room ? body.room : body;
  console.log(
    `[query] count=${room && room.count} members=${(room && room.members) || []} ` +
      `socketRoomConns=${body && body.socketRoomConns} registryPlayers=${body && body.registryPlayers}`
  );

  a.close();
  b.close();

  if (stale.status !== 'error' || !/stale/i.test(stale.error || '')) {
    throw new Error('expected old connection message to be rejected as stale');
  }

  console.log('RECONNECT SCENARIO OK (official socket.io-client)');
}

async function scenarioLoad(args) {
  const n = args.clients;
  const clients = [];
  const started = Date.now();

  for (let i = 0; i < n; i++) {
    const socket = await connect(args);
    const join = await emitAck(socket, 'RoomJoin', {
      roomId: args.room, playerId: `load-${String(i).padStart(3, '0')}`,
    });

    if (join.status !== 'success') {
      throw new Error(`join ${i} failed: ${JSON.stringify(join)}`);
    }

    clients.push(socket);
  }

  console.log(`joined ${n} official socket.io clients in ${Date.now() - started}ms`);

  const queryLat = [];
  const msgLat = [];
  let okMessages = 0;
  let failedMessages = 0;

  const workers = 20;
  const perWorker = 25;

  await Promise.all(
    Array.from({ length: workers }, async (_, worker) => {
      const socket = clients[worker % n];

      for (let i = 0; i < perWorker; i++) {
        let t0 = process.hrtime.bigint();
        const q = await emitAck(socket, 'RoomQuery', { roomId: args.room });
        queryLat.push(Number(process.hrtime.bigint() - t0) / 1e6);
        if (q.status !== 'success') throw new Error(`query failed: ${JSON.stringify(q)}`);

        t0 = process.hrtime.bigint();
        const m = await emitAck(socket, 'RoomMessage', {
          roomId: args.room, event: 'tick', data: { i },
        });
        msgLat.push(Number(process.hrtime.bigint() - t0) / 1e6);

        if (m.status === 'success') okMessages++;
        else {
          failedMessages++;
          console.error('message failure:', JSON.stringify(m));
        }
      }
    })
  );

  reportLatencies('query  ', queryLat);
  reportLatencies('message', msgLat);
  console.log(`messages ok=${okMessages} failed=${failedMessages}`);

  for (const socket of clients) socket.close();

  if (percentile(queryLat, 95) > 20 || percentile(queryLat, 99) > 50) {
    throw new Error('query latency budget exceeded (ms)');
  }

  if (percentile(msgLat, 95) > 20 || percentile(msgLat, 99) > 50) {
    throw new Error('message latency budget exceeded (ms)');
  }

  console.log('LOAD SCENARIO OK: P95<=20ms P99<=50ms over the official socket.io link');
}

async function scenarioCycles(args) {
  const cycles = args.cycles;
  const observer = await connect(args);
  await emitAck(observer, 'RoomJoin', { roomId: args.room, playerId: 'observer' });

  const started = Date.now();

  for (let cycle = 0; cycle < cycles; cycle++) {
    const player = `cycle-player-${String(cycle % 10).padStart(2, '0')}`;

    const a = await connect(args);
    await emitAck(a, 'RoomJoin', { roomId: args.room, playerId });
    a.close();

    const b = await connect(args);
    await emitAck(b, 'RoomJoin', { roomId: args.room, playerId });
    b.close();

    if (cycle % 50 === 49) {
      const q = await emitAck(observer, 'RoomQuery', { roomId: args.room });
      const room = q.response && q.response.room ? q.response.room : q.response;
      console.log(`cycle ${cycle + 1}: room count=${room && room.count}`);
    }
  }

  observer.close();
  console.log(`completed ${cycles} real cycles in ${Date.now() - started}ms`);
  console.log('CYCLES SCENARIO DONE');
}

async function main() {
  const args = parseArgs(process.argv);

  switch (args.scenario) {
    case 'join':
      await scenarioJoin(args);
      break;
    case 'reconnect':
      await scenarioReconnect(args);
      break;
    case 'load':
      await scenarioLoad(args);
      break;
    case 'cycles':
      await scenarioCycles(args);
      break;
    default:
      throw new Error(`unknown scenario ${args.scenario}`);
  }
}

main().catch((err) => {
  console.error('SCENARIO FAILED:', err && err.stack ? err.stack : err);
  process.exit(1);
});
