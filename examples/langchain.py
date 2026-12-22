"""LangChain Python: invoke, tools and structured output.

Install: pip install langchain-openai pydantic
Run:     SLUICE_KEY=gw_... python examples/langchain.py
"""
import os

from langchain_core.tools import tool
from langchain_openai import ChatOpenAI
from pydantic import BaseModel

llm = ChatOpenAI(
    model="balanced",
    api_key=os.environ["SLUICE_KEY"],
    base_url=os.environ.get("SLUICE_BASE_URL", "http://127.0.0.1:8787/v1"),
    use_responses_api=False,
    max_retries=0,
    timeout=180,
)

print(llm.invoke("Explain what an LLM gateway does in one sentence.").content)


@tool
def get_weather(city: str) -> str:
    """Current weather for a city."""
    return f"Sunny and 31C in {city}"


with_tools = llm.bind_tools([get_weather])
history = [("human", "What's the weather in Pune?")]
ai = with_tools.invoke(history)
history.append(ai)
for call in ai.tool_calls:
    history.append(get_weather.invoke(call))  # returns a ToolMessage
print(with_tools.invoke(history).content)


class Location(BaseModel):
    city: str
    country: str


print(llm.with_structured_output(Location, method="json_schema", strict=True).invoke("I live in Pune, India."))
