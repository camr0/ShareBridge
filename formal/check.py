"""Model-check the channel design, then check that each known mistake is caught.

TLA2TOOLS_JAR=/path/to/tla2tools.jar python3 check.py [name filter]
"""
import concurrent.futures
import os
import re
import shutil
import subprocess
import sys
import tempfile
import time

HERE = os.path.dirname(os.path.abspath(__file__))
JAR = os.environ.get('TLA2TOOLS_JAR') or sys.exit('set TLA2TOOLS_JAR to tla2tools.jar')
BULK = '{"bulk"}'

MODELS = {
    'Transfers': dict(
        constants=dict(
            Chan='{"bulk","media"}', Confirmed=BULK, Wire='"shared"', Window=3, CreditStep=1,
            ChunkCost=2, Chunks=2, MaxReq=2, Stuck='{}', ReadLoop='"demux"', Busy='"queue"',
            CancelSettles='TRUE', HeaderOn='"channel"', CountOn='"page confirms"', FailSays='"cancel"'),
        invariants=['NoProtocolError', 'Bounded', 'CreditSane', 'CountedFinished'],
        properties=['Progress', 'Frees', 'AllCounted']),
    'Seek': dict(
        constants=dict(MaxReq=4, Chunks=2, WaitOld='TRUE', KeepOld='TRUE', OneSeek='TRUE'),
        invariants=['NoProtocolError'], properties=['Answered', 'Keeps']),
    'StripedBulk': dict(
        constants=dict(N=3, Aux='{1,2}', Window=2, Frontier=2, MaxCopies=1, Buffer=2, Hedge='TRUE',
                       PrimaryHelps='TRUE', PrimarySteps='TRUE', Dedupe='TRUE', AckAgain='TRUE'),
        invariants=['InOrderOnce', 'ReorderBounded', 'AckSane'],
        properties=['AllArrive', 'AllForgotten']),
}

LIVENESS = 'a progress property'
# name, model, changed constants, what must be violated (None: everything holds)
RUNS = [
    ('relay, both consumers work', 'Transfers', dict(MaxReq=1), None),
    ('direct, both consumers work', 'Transfers', dict(MaxReq=1, Wire='"split"'), None),
    ('relay, bulk consumer stuck for good', 'Transfers', dict(MaxReq=1, Stuck=BULK), None),
    ('direct, bulk consumer stuck for good', 'Transfers', dict(MaxReq=1, Wire='"split"', Stuck=BULK), None),
    ('cancel and retry, slow credit', 'Transfers', dict(Chan=BULK, MaxReq=3, Window=5, CreditStep=3, Chunks=3), None),
    ('stuck transfer cancelled and retried', 'Transfers', dict(Chan=BULK, MaxReq=3, Stuck=BULK), None),
    ('seeks, refusals and replacements', 'Seek', {}, None),
    ('striped bulk, two extra stripes die or hang', 'StripedBulk', dict(N=2), None),
    ('striped bulk, extra stripes hang with full buffers', 'StripedBulk', dict(N=2, Buffer=1), None),
    ('striped bulk, one extra stripe', 'StripedBulk', dict(N=3, Aux='{1}'), None),
    ('MISTAKE header on control (the bug fixed in #130)', 'Transfers',
     dict(MaxReq=1, Chan=BULK, HeaderOn='"control"'), 'NoProtocolError'),
    ('MISTAKE relay read loop waits for the handler', 'Transfers',
     dict(MaxReq=1, Stuck=BULK, ReadLoop='"waits for handler"'), LIVENESS),
    ('MISTAKE refuse a request while the last one unwinds', 'Transfers', dict(Chan=BULK, Busy='"refuse"'), LIVENESS),
    ('MISTAKE cancel leaves a blocked handler waiting', 'Transfers',
     dict(Chan=BULK, Stuck=BULK, CancelSettles='FALSE'), LIVENESS),
    ('MISTAKE largest message plus credit step exceeds the window', 'Transfers',
     dict(Chan=BULK, CreditStep=3, Chunks=3), LIVENESS),
    ('MISTAKE count a download when its last byte is sent', 'Transfers',
     dict(Chan=BULK, CountOn='"last byte sent"'), 'CountedFinished'),
    ('MISTAKE a failed save is not reported', 'Transfers',
     dict(Chan=BULK, FailSays='"nothing"'), LIVENESS),
    ('MISTAKE new stream starts before the old one stops', 'Seek', dict(WaitOld='FALSE'), 'NoProtocolError'),
    ('MISTAKE a seek drops the running stream at once', 'Seek', dict(KeepOld='FALSE'), LIVENESS),
    ('MISTAKE the page seeks again before the last seek is answered', 'Seek', dict(MaxReq=3, OneSeek='FALSE'), LIVENESS),
    ('MISTAKE no resend after a stripe dies', 'StripedBulk', dict(Hedge='FALSE'), LIVENESS),
    ('MISTAKE primary refuses to resend', 'StripedBulk', dict(PrimaryHelps='FALSE'), LIVENESS),
    ('MISTAKE primary carries nothing while hung stripes are full', 'StripedBulk',
     dict(N=2, Buffer=1, PrimarySteps='FALSE'), LIVENESS),
    ('MISTAKE page keeps duplicate messages', 'StripedBulk', dict(Dedupe='FALSE'), 'InOrderOnce'),
    ('MISTAKE a lost acknowledgement is never repeated', 'StripedBulk', dict(AckAgain='FALSE'), LIVENESS),
]


def run(case):
    name, module, changes, want = case
    model = MODELS[module]
    work = tempfile.mkdtemp()
    shutil.copy(os.path.join(HERE, module + '.tla'), work)
    lines = ['SPECIFICATION Spec', 'CHECK_DEADLOCK FALSE', 'CONSTANTS']
    lines += [f'  {key} = {value}' for key, value in {**model['constants'], **changes}.items()]
    lines += [f'INVARIANT {item}' for item in model['invariants']]
    lines += [f'PROPERTY {item}' for item in model['properties']]
    with open(os.path.join(work, module + '.cfg'), 'w') as config:
        config.write('\n'.join(lines) + '\n')
    started = time.time()
    output = subprocess.run(
        [os.environ.get('JAVA', 'java'), f'-Djava.io.tmpdir={work}', '-XX:+UseParallelGC', '-Xmx2g', '-cp', JAR, 'tlc2.TLC', '-workers', '2',
         '-metadir', os.path.join(work, 'meta'), module + '.tla'],
        capture_output=True, text=True, cwd=work).stdout
    shutil.rmtree(work)
    broken = re.search(r'Invariant (\w+) is violated', output)
    if broken:
        result = broken.group(1)
    elif 'Temporal properties were violated' in output:
        result = LIVENESS
    else:
        result = None if 'No error has been found' in output else 'ERROR'
    states = re.findall(r'([\d,]+) distinct states found', output)
    return result == want, name, result or 'holds', states[-1] if states else '?', time.time() - started, output


failures = 0
chosen = [case for case in RUNS if len(sys.argv) < 2 or sys.argv[1] in case[0]]
with concurrent.futures.ThreadPoolExecutor(int(os.environ.get("JOBS", "3"))) as pool:
    for passed, name, result, states, seconds, output in pool.map(run, chosen):
        print(f"{'ok  ' if passed else 'FAIL'} {name}: {result}, {states} states, {seconds:.0f}s", flush=True)
        if not passed:
            failures += 1
            print('\n'.join(output.splitlines()[-int(os.environ.get('TAIL', '40')):]))
sys.exit(bool(failures))
