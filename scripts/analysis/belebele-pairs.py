#!/usr/bin/env python3
"""Pairs for `sb-eval retrieval` from Belebele (facebook/belebele, CC-BY-SA-4.0):
the same 488 passages, translated by people into Iraqi and formal Arabic.

    belebele-pairs.py <folder with acm_Arab.jsonl and arb_Arab.jsonl> halves|questions > pairs.jsonl

halves:    the first half of the Iraqi passage and the second half of the
           formal one: one story, other words, other dialect.
questions: an Iraqi question and the formal passage that answers it.

Each has as many wrong pairs: the wrong passage whose letters look most like
the text. Keep the output outside git."""
import json,random,re,sys,math,collections
random.seed(42)
P={}
for l in("acm","arb"):
    for r in map(json.loads,open(f"{sys.argv[1]}/{l}_Arab.jsonl")):
        P.setdefault((r["link"],r["question_number"]),{})[l]=(r["flores_passage"],r["question"])
def halves(t):
    s=[x for x in re.split(r"(?<=[.!?؟])\s+",t) if x.strip()]
    return (" ".join(s[:len(s)//2])," ".join(s[len(s)//2:])) if len(s)>1 else None
rows,seen=[],set()
for k,p in sorted(P.items()):
    if len(p)<2: continue
    (a,q),(b,_)=p["acm"],p["arb"]
    if sys.argv[2]=="questions": rows.append((q,b))
    elif b not in seen:
        seen.add(b); x,y=halves(a),halves(b)
        if x and y: rows.append((x[0],y[1]))
g=lambda t:collections.Counter(t[i:i+3] for i in range(len(t)-2))
docs=sorted({b for _,b in rows}); G={d:g(d) for d in docs}
df=collections.Counter(x for c in G.values() for x in c); idf=lambda x:math.log(len(docs)/(1+df[x])+1)
V={}
def vec(c):
    v={x:n*idf(x) for x,n in c.items()}; m=math.sqrt(sum(y*y for y in v.values())) or 1
    return {x:y/m for x,y in v.items()}
V={d:vec(G[d]) for d in docs}
n=r1=0
for a,b in rows:
    va=vec(g(a)); near=sorted(docs,key=lambda d:-sum(y*V[d].get(x,0) for x,y in va.items()))
    r1+=near[0]==b
    hard=next(d for d in near if d!=b)       # the wrong text that looks most like it
    for t,s in((b,"story"),(hard,"different")):
        n+=1; print(json.dumps({"id":str(n),"a":a,"b":t,"same":s},ensure_ascii=False))
print(f"{sys.argv[2]}: {len(rows)} questions of {len(docs)} texts; letter matching finds the right one first in {100*r1/len(rows):.0f}%",file=sys.stderr)
