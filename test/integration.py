#!/usr/bin/env python3
"""Exercise the plugin against a separately built CPA server and a local upstream."""
import json
import os
import pathlib
import socket
import subprocess
import sys
import tempfile
import threading
import time
import urllib.error
import urllib.request
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer

if len(sys.argv) != 2:
    raise SystemExit('usage: python3 test/integration.py /path/to/cli-proxy-api')
cpa = pathlib.Path(sys.argv[1]).resolve()
root = pathlib.Path(__file__).resolve().parent.parent
calls = []

class Upstream(BaseHTTPRequestHandler):
    def do_POST(self):
        body = json.loads(self.rfile.read(int(self.headers['Content-Length'])))
        model = body['model']
        calls.append(model)
        if model == 'first':
            self.send_response(503)
            self.end_headers()
            self.wfile.write(b'{"error":{"message":"temporarily unavailable"}}')
            return
        self.send_response(200)
        if body.get('stream'):
            self.send_header('Content-Type', 'text/event-stream')
            self.end_headers()
            self.wfile.write(b'data: {"id":"x","object":"chat.completion.chunk","created":1,"model":"second","choices":[{"index":0,"delta":{"content":"ok"},"finish_reason":"stop"}]}\n\ndata: [DONE]\n\n')
            return
        self.send_header('Content-Type', 'application/json')
        self.end_headers()
        answer = '2' if model == 'judge' else 'ok'
        prompt = body.get('messages', [{}])[0].get('content', '')
        if model == 'judge' and prompt.startswith('Create a routing group'):
            answer = json.dumps({'id':'draft','name':'Draft','routing':'order','classifier':'judge','members':[{'model':'judge'},{'model':'second'}],'rules':[{'intent':'hard','use':'second'}]})
        elif model == 'judge' and prompt.startswith('Update the existing routing group'):
            answer = json.dumps({'id':'renamed','name':'Draft','routing':'order','classifier':'judge','members':[{'model':'second'},{'model':'judge'}],'rules':[{'intent':'hard','use':'second'}]})
        self.wfile.write(json.dumps({'id':'x','object':'chat.completion','created':1,'model':model,'choices':[{'index':0,'message':{'role':'assistant','content':answer},'finish_reason':'stop'}],'usage':{'prompt_tokens':1,'completion_tokens':1,'total_tokens':2}}).encode())
    def log_message(self, *_):
        pass

def free_port():
    with socket.socket() as s:
        s.bind(('127.0.0.1', 0))
        return s.getsockname()[1]

def request(port, path, body=None):
    headers = {'Authorization':'Bearer client-test'}
    if body is not None:
        headers['Content-Type'] = 'application/json'
        body = json.dumps(body).encode()
    with urllib.request.urlopen(urllib.request.Request(f'http://127.0.0.1:{port}{path}', data=body, headers=headers), timeout=15) as response:
        return response.read()

upstream = ThreadingHTTPServer(('127.0.0.1', 0), Upstream)
threading.Thread(target=upstream.serve_forever, daemon=True).start()
with tempfile.TemporaryDirectory(prefix='magpie-cpa-test-') as tmp:
    tmp = pathlib.Path(tmp)
    plugins = tmp / 'plugins'
    plugins.mkdir()
    extension = '.dylib' if sys.platform == 'darwin' else '.dll' if sys.platform == 'win32' else '.so'
    plugin = plugins / ('magpie-router-group' + extension)
    subprocess.run(['go','build','-buildmode=c-shared','-o',str(plugin),'./cmd/plugin'], cwd=root, check=True)
    port = free_port()
    (tmp / 'config.yaml').write_text(f'''config-version: 8
server:
  host: 127.0.0.1
  port: {port}
  kv-store:
    disabled: true
management:
  secret-key: management-test
  disable-control-panel: true
access:
  api-keys: [client-test]
auth:
  auth-dir: {tmp / 'auth'}
api-keys:
  openai-compatibility:
    - name: mock
      base-url: http://127.0.0.1:{upstream.server_port}/v1
      keys:
        - api-key: upstream-test
      models:
        - name: first
          alias: first
        - name: second
          alias: second
        - name: judge
          alias: judge
        - name: limited
          alias: limited
        - name: backup
          alias: backup
plugins:
  enabled: true
  dir: {plugins}
  configs:
    magpie-router-group:
      enabled: true
      groups:
        - id: judge-pool
          routing: order
          members: [judge]
        - id: group-intent
          routing: order
          classifier: group/judge-pool
          members: [first, second]
          rules:
            - intent: easy
              use: first
            - intent: hard
              use: second
        - id: intent
          routing: order
          classifier: judge
          members: [first, second]
          rules:
            - intent: easy
              use: first
            - intent: hard
              use: second
        - id: fallback
          routing: order
          members: [first, second]
        - id: token-limit
          routing: order
          members: [limited, backup]
          rules:
            - pause: true
              use: limited
              after: {{tokens: 1}}
''')
    with (tmp/'server.log').open('w+') as log:
        process = subprocess.Popen([str(cpa),'--config',str(tmp/'config.yaml'),'--local-model'],cwd=tmp,stdout=log,stderr=subprocess.STDOUT)
        try:
            for _ in range(100):
                if process.poll() is not None:
                    log.seek(0)
                    raise RuntimeError('CPA exited: '+log.read())
                try:
                    models = json.loads(request(port,'/v1/models'))
                    if any(m['id']=='group/intent' for m in models['data']):
                        break
                except (OSError, urllib.error.URLError):
                    pass
                time.sleep(.1)
            else:
                raise RuntimeError('CPA plugin did not register')
            body={'model':'group/intent','messages':[{'role':'user','content':'Build a complex system'}]}
            calls.clear()
            result=json.loads(request(port,'/v1/chat/completions',body))
            assert result['model']=='second' and calls==['judge','second'], (result,calls)
            calls.clear()
            grouped=dict(body, model='group/group-intent')
            result=json.loads(request(port,'/v1/chat/completions',grouped))
            assert result['model']=='second' and calls==['judge','second'], (result,calls)
            calls.clear()
            body['stream']=True
            stream=request(port,'/v1/chat/completions',body).decode()
            assert 'data: [DONE]' in stream and '"content":"ok"' in stream and calls==['judge','second'], (stream,calls)
            calls.clear()
            body={'model':'group/fallback','messages':[{'role':'user','content':'test'}]}
            result=json.loads(request(port,'/v1/chat/completions',body))
            assert result['model']=='second' and calls==['first','second'], (result,calls)
            # CPA delivers each completed call through usage.handle. Once
            # limited has reported its usage, the next request must route to
            # backup instead of limited.
            calls.clear()
            body={'model':'group/token-limit','messages':[{'role':'user','content':'token limit test'}]}
            result=json.loads(request(port,'/v1/chat/completions',body))
            assert result['model']=='limited' and calls==['limited'], (result,calls)
            deadline=time.time()+5
            routed=''
            while time.time()<deadline:
                result=json.loads(request(port,'/v1/chat/completions',body))
                routed=result['model']
                if routed=='backup':
                    break
                time.sleep(.1)
            assert routed=='backup', ('token-limit pause did not take effect', calls)
            assert 'backup' in calls, calls
            headers={'Authorization':'Bearer management-test'}
            def manage(path, body=None):
                hdr=dict(headers)
                if body is not None:
                    hdr['Content-Type']='application/json'
                    body=json.dumps(body).encode()
                try:
                    with urllib.request.urlopen(urllib.request.Request(f'http://127.0.0.1:{port}'+path,data=body,headers=hdr),timeout=15) as response:
                        return json.load(response)
                except urllib.error.HTTPError as error:
                    log.flush(); log.seek(0)
                    raise RuntimeError(error.read().decode() + '\n' + log.read()) from error
            entries=manage('/v8/management/plugins')['plugins']
            headers['X-CPA-Plugin-Generation']=str(next(p['runtime_generation'] for p in entries if p['id']=='magpie-router-group'))
            prefix='/v8/management/plugin-routes/magpie-router-group/plugins/magpie-router-group/'
            calls.clear()
            sample = {'group':'group/group-intent','sample':{'message':'帮我分析这个bug成因并修复'}}
            manual = manage(prefix+'simulate', sample)
            assert manual['candidates'][0]['model'] == 'first' and not calls, manual
            classified = manage(prefix+'simulate', dict(sample, classify=True))
            assert classified['classifications'][0]['intent'] == 'hard', classified
            assert classified['candidates'][0]['model'] == 'second' and calls == ['judge'], classified
            draft=manage(prefix+'draft',{'model':'judge','text':'Route hard tasks to a strong model'})
            assert draft['classifier']=='judge' and draft['rules'][0]['use']=='second', draft
            assert manage(prefix+'validate',{'groups':[draft]})['valid']
            edited=manage(prefix+'draft',{'model':'judge','text':'Prefer second, then first','before':draft})
            assert edited['id']=='draft' and [m['model'] for m in edited['members']]==['second','judge'], edited
            assert manage(prefix+'validate',{'groups':[edited]})['valid']
            grouped_draft=manage(prefix+'draft',{'model':'group/judge-pool','text':'Route hard tasks to a strong model'})
            assert grouped_draft['classifier']=='judge', grouped_draft
            print('CPA model discovery, intent routing, streaming, failover, token-limit pause, smart drafts, and smart edits passed')
        finally:
            process.terminate()
            try:
                process.wait(timeout=10)
            except subprocess.TimeoutExpired:
                process.kill()
                process.wait()
upstream.shutdown()
