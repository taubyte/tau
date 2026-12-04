# A function on the warp tier in Python: it answers the method and the body it
# was sent, so a caller can tell the request reached it whole.
from tau import Response

from answer import answer


async def on_fetch(request):
    return Response(answer(request.method, await request.text()))
