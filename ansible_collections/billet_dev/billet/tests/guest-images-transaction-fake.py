"""The systemctl and the billets guest-images-transaction.yml runs, over a host that is a JSON file.

The host is two units, up or down, and a log of what was done to them and of every question and pull of
guest images, each marked with whether the node was serving when it came. An executable is the one it is
named: `installed` is the billet the host runs, `previous` and `candidate` the transaction's two.
"""
import json
import pathlib
import sys

sys.dont_write_bytecode = True
tool, host_file, args = sys.argv[1], pathlib.Path(sys.argv[2]), sys.argv[3:]
host = json.loads(host_file.read_text())
units = host['units']
node = units['billet-node.service']


def log(line):
    host['log'].append(line)
    host_file.write_text(json.dumps(host))


def once(line):
    if host['log'][-1:] != [line]:
        log(line)


def refuse():
    sys.exit('guest-images-transaction: the ' + tool + ' fake does not answer ' + repr(args))


def properties(unit):
    up = unit['active']
    return {
        'LoadState': 'loaded', 'ActiveState': 'active' if up else 'inactive', 'SubState': 'running' if up else 'dead',
        # PID 1 IS A REAL PROCESS, whose command line finalize reads for the probe's flag.
        'MainPID': '1' if up else '0', 'ControlPID': '0', 'Result': 'success', 'NRestarts': '0', 'Job': '',
        'InvocationID': unit['invocation'] if up else '',
        'ActiveEnterTimestampMonotonic': '1', 'ExecMainStartTimestampMonotonic': '1',
    }


def systemctl():
    verb = args[0]
    if verb == 'daemon-reload':
        return
    name = args[-1]
    if name not in units:
        # THE UPLINK SHAPER, which this host does not enable.
        if verb == 'is-enabled':
            sys.exit(1)
        refuse()
    unit = units[name]
    if verb == 'show':
        wanted = [a.split('=', 1)[1] for a in args if a.startswith('--property=')]
        for key, value in properties(unit).items():
            if not wanted or key in wanted:
                print(value if '--value' in args else key + '=' + value)
    elif verb == 'is-active':
        print('active' if unit['active'] else 'inactive')
        sys.exit(0 if unit['active'] else 3)
    elif verb == 'is-enabled':
        print('enabled' if unit['enabled'] else 'disabled')
        sys.exit(0 if unit['enabled'] else 1)
    elif verb in ('enable', 'disable'):
        unit['enabled'] = verb == 'enable'
        host_file.write_text(json.dumps(host))
    elif verb in ('start', 'restart', 'stop'):
        unit['active'] = verb != 'stop'
        if unit is node:
            # A NODE SET TO HAND OVER LEAVES ITS GUESTS RUNNING unless its stop was asked to drain, and one
            # that was killed leaves them whatever it was asked.
            host['guests'] = verb != 'stop' or bool(host['case'].get('killed')) or (
                bool(host['case'].get('handoff')) and not (host_file.parent / 'drain-request').exists())
        log(verb + ' ' + name)
    else:
        refuse()


def ending():
    # A CHECK OF A STOPPED NODE, answered as its record does. One asked of a node still up is this
    # scenario's own mistake.
    if node['active']:
        refuse()
    fixtures = pathlib.Path(__file__).resolve().parent / 'fixtures' / 'node-ending'
    call = args[2]
    proved = True
    if call == 'check':
        # LOGGED ONCE, however many of the executables are asked it.
        once('prove the node ' + ('drained' if '--drain' in args else 'stopped'))
        proved = not host['case'].get('killed') and not (host['guests'] and '--drain' in args)
    doc = json.loads((fixtures / (call + ('-proved.json' if proved else '-unproved.json'))).read_text())
    for member in ('invocation', 'drain'):
        doc.pop(member, None)
    if '--invocation' in args:
        doc['invocation'] = args[args.index('--invocation') + 1]
    if '--drain' in args:
        doc['drain'] = True
    print(json.dumps(doc))
    sys.exit(0 if proved else 2)


def images():
    serving = (' while the node serves' if node['active']
               else ' beside its guests' if host['guests'] else ' with the node stopped')
    # THE STAGED CONFIGURATION, never the one installed: the candidate judges what its own tiers boot.
    if args[args.index('--config') + 1] != str(host_file.parent / 'recovery' / 'billet.yaml.candidate'):
        refuse()
    if args[1] == 'pull':
        log('pull ' + ' '.join(a for a in args[2:] if a.startswith('--') and a != '--config') + ' ' + args[-1] + serving)
        sys.exit(host['case'].get('download_rc', 0) if '--download-only' in args else 0)
    if args[1] != 'compatible':
        refuse()
    result = pathlib.Path(args[args.index('--result-file') + 1])
    asked = 'without a boot' if '--no-boot' in args else 'with a boot'
    log('ask ' + asked + serving)
    answer = host['case']['no_boot' if '--no-boot' in args else 'boot']
    # A CANDIDATE CLEARS THE LAST ANSWER BEFORE IT GIVES ITS OWN, unless it died before it could.
    if 'names' in answer or not answer.get('died'):
        result.unlink(missing_ok=True)
    if 'names' in answer:
        result.write_text(''.join(n + '\n' for n in answer['names']))
    sys.stderr.write(answer.get('says', ''))
    sys.exit(answer['rc'])


if tool == 'systemctl':
    systemctl()
elif tool == 'systemd-cgls':
    sys.stderr.write('Unit ' + args[-1] + ' not found.\n')
    sys.exit(1)
elif tool == 'sync':
    pass
elif tool in ('installed', 'previous', 'candidate') and args[:2] == ['node', 'ending']:
    ending()
elif tool == 'candidate' and args[:1] == ['images']:
    images()
else:
    refuse()
